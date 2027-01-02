//! Serialized transitions for the hibernating WebSocket host.
mod device;
#[cfg(target_arch = "wasm32")]
pub mod platform;
pub use device::DeviceGrant;
#[cfg(test)]
#[path = "runtime_tests.rs"]
mod tests;

use serde::{Deserialize, Serialize};
use serde_bytes::ByteBuf;
use std::{collections::BTreeMap, time::Duration};
use windshare_relay_access::{
    AccountId,
    trust::{Generation, TrustStore},
};
use windshare_relay_pairing::{
    Command, Error, Frame, InputBudget, Quotas, Service, Socket, SourceBucket,
    hibernation::{LimitKey, RecoveryError, Report},
};
pub use windshare_relay_pairing::{Grant, MAX_SENDER_COMMAND, Policy};

/// Only sent over the private Worker-to-object binding.
#[derive(Serialize, Deserialize)]
pub enum Admission {
    Anonymous(SourceBucket),
    Device(SourceBucket, DeviceGrant),
    Account {
        source: SourceBucket,
        generation: Generation,
        account: AccountId,
        expires_at: u64,
    },
    Join(SourceBucket),
}

#[derive(Default, Deserialize)]
pub struct Inventory {
    generation: Option<ByteBuf>,
    leases: Vec<(u16, ByteBuf)>,
    limits: Vec<(String, ByteBuf)>,
    sockets: Vec<(Socket, Option<ByteBuf>)>,
}

#[derive(Deserialize)]
pub enum Input {
    Open(Socket, String),
    Message(Socket, ByteBuf),
    Refresh(Socket, DeviceGrant),
    Disconnect(Socket),
    Alarm,
}

#[derive(Default, Serialize)]
pub struct Effects {
    refresh: Option<(Socket, [u8; 16])>,
    generation: Option<ByteBuf>,
    leases: Vec<(u16, Option<ByteBuf>)>,
    limits: Vec<(String, u64, ByteBuf)>,
    attachments: Vec<(Socket, ByteBuf)>,
    frames: Vec<(Socket, ByteBuf, String)>,
    closes: Vec<Socket>,
    deadline: Option<u64>,
    upgrade: Option<Result<Socket, u16>>,
    report: Option<Report>,
}

pub struct Runtime {
    service: Service,
    next_reap: Option<Duration>,
    generation: Option<Generation>,
    inputs: BTreeMap<Socket, InputBudget>,
}

fn millis(at: Duration) -> u64 {
    u64::try_from(at.as_millis()).unwrap_or(u64::MAX)
}

impl Runtime {
    /// # Errors
    /// Reject corrupt rows before accepting any traffic on a cold shard.
    pub fn restore(
        now: Duration,
        policy: Policy,
        inventory: &Inventory,
    ) -> Result<(Self, Effects), RecoveryError> {
        let leases = inventory
            .leases
            .iter()
            .map(|(key, row)| {
                Ok((
                    (*key).try_into().map_err(|_| RecoveryError::InvalidLease)?,
                    row.as_ref(),
                ))
            })
            .collect::<Result<Vec<_>, RecoveryError>>()?;
        let limits = inventory
            .limits
            .iter()
            .map(|(key, row)| {
                let key: LimitKey =
                    serde_json::from_str(key).map_err(|_| RecoveryError::InvalidLimit)?;
                Ok((key, row.as_ref()))
            })
            .collect::<Result<Vec<_>, RecoveryError>>()?;
        let restored = Service::restore(
            now,
            policy,
            Quotas::default(),
            leases,
            limits,
            inventory
                .sockets
                .iter()
                .map(|(id, bytes)| (*id, bytes.as_ref().map(AsRef::as_ref))),
        )?;
        // Expiry must never erase the rollback barrier during hibernation.
        let generation = inventory
            .generation
            .as_ref()
            .map(|bytes| Generation::decode(bytes).map_err(|_| RecoveryError::InvalidTrust))
            .transpose()?;
        let mut runtime = Self {
            generation,
            service: restored.service,
            next_reap: None,
            inputs: BTreeMap::new(),
        };
        runtime.service.retain_generation(generation);
        let mut effects = Effects {
            report: Some(restored.report),
            ..Effects::default()
        };
        for frame in restored.departures {
            runtime.stage(frame, &mut effects);
        }
        let changes = runtime.settle(now, effects)?;
        Ok((runtime, changes))
    }

    /// # Errors
    /// The host must invalidate the runtime on an unsettled transition,
    /// failed persistence or incomplete delivery of socket attachments.
    pub fn apply(&mut self, now: Duration, input: Input) -> Result<Effects, RecoveryError> {
        let mut effects = Effects::default();
        // An alarm may arrive after a join or a pending authority response.
        // Use the last checkpoint's deadline to avoid rescanning on every frame.
        if self.next_reap.is_some_and(|at| now >= at) {
            self.service.reap(now);
            self.drain_closed(now, &mut effects);
        }
        match input {
            Input::Open(socket, admission) => {
                effects.upgrade = Some(self.open(now, socket, &admission, &mut effects));
            }
            Input::Refresh(socket, grant) => self.refresh(now, socket, grant),
            Input::Message(socket, _) | Input::Disconnect(socket)
                if effects.closes.contains(&socket) => {}
            Input::Message(socket, bytes) => match self.command(now, socket, &bytes) {
                Ok(Some(frame)) => {
                    effects.refresh = self.revalidation(now, &frame);
                    self.stage(frame, &mut effects);
                }
                Ok(None) => {}
                Err(Error::Backpressure(target)) => self.retire(now, target, &mut effects),
                Err(_) => self.retire(now, socket, &mut effects),
            },
            Input::Disconnect(socket) => self.retire(now, socket, &mut effects),
            Input::Alarm => {}
        }
        self.settle(now, effects)
    }

    fn open(
        &mut self,
        now: Duration,
        socket: Socket,
        admission: &str,
        effects: &mut Effects,
    ) -> Result<Socket, u16> {
        let mut advance = None;
        let opened = match serde_json::from_str(admission).map_err(|_| 403_u16)? {
            Admission::Anonymous(source) => {
                self.service
                    .open_sender(now, socket, source, Grant::Anonymous)
            }
            Admission::Join(source) => self.service.open_receiver(now, socket, source),
            Admission::Device(source, grant) => {
                self.service.open_sender(now, socket, source, grant.into())
            }
            Admission::Account {
                source,
                generation,
                account,
                expires_at,
            } => {
                // The edge verified both signatures before forwarding the
                // claims. Only this serialized shard can order concurrent upgrades.
                let mut trust = TrustStore::default();
                if let Some(current) = self.generation {
                    if current.issuer != generation.issuer {
                        return Err(403);
                    }
                    if current.number > generation.number {
                        return Err(409);
                    }
                    trust.remember(current).map_err(|_| 503_u16)?;
                }
                trust
                    .accept(generation, now.as_secs())
                    .map_err(|_| 403_u16)?;
                if self.generation != Some(generation) {
                    advance = Some(generation);
                }
                self.service.open_sender(
                    now,
                    socket,
                    source,
                    Grant::Account {
                        issuer: generation.issuer,
                        generation: generation.number,
                        account,
                        valid_until: Duration::from_secs(expires_at),
                    },
                )
            }
        };
        opened.map_err(|reason| match reason {
            Error::Forbidden => 403_u16,
            Error::Connection(_) => 429,
            _ => 503,
        })?;
        if let Some(next) = advance {
            self.generation = Some(next);
            effects.generation = Some(ByteBuf::from(next.encode()));
            self.service.retain_generation(self.generation);
        }
        Ok(socket)
    }

    fn command(
        &mut self,
        now: Duration,
        socket: Socket,
        bytes: &[u8],
    ) -> Result<Option<Frame>, Error> {
        if !self
            .inputs
            .entry(socket)
            .or_default()
            .admit(now, bytes.len())
        {
            return Err(Error::Closing);
        }
        Command::prepare(bytes, getrandom::fill)
            .map_err(|_| Error::Closing)?
            .dispatch(&mut self.service, now, socket)
    }

    fn stage(&mut self, frame: Frame, effects: &mut Effects) {
        effects.frames.push((
            frame.socket(),
            ByteBuf::from(frame.bytes()),
            format!("{:?}", frame.event()),
        ));
        self.service.written(frame);
    }

    fn retire(&mut self, now: Duration, socket: Socket, effects: &mut Effects) {
        self.inputs.remove(&socket);
        // A full sender queue may drop a departure. Its handshake timeout
        // remains authoritative, and unrelated leases must stay connected.
        if let Ok(Some(frame)) = self.service.disconnect(now, socket) {
            self.stage(frame, effects);
        }
        effects.closes.push(socket);
    }

    fn drain_closed(&mut self, now: Duration, effects: &mut Effects) {
        // Closing a sender can detach more receivers and generate new writes.
        loop {
            let pending: Vec<_> = self.service.drain_closed().collect();
            if pending.is_empty() {
                break;
            }
            for socket in pending {
                self.retire(now, socket, effects);
            }
        }
    }

    fn settle(&mut self, now: Duration, mut effects: Effects) -> Result<Effects, RecoveryError> {
        self.drain_closed(now, &mut effects);
        let checkpoint = self.service.checkpoint(now)?;
        effects.leases = checkpoint
            .leases
            .into_iter()
            .map(|(slot, row)| (slot.index(), row.map(ByteBuf::from)))
            .collect();
        for limit in checkpoint.limits {
            let key = serde_json::to_string(&limit.key).map_err(|_| RecoveryError::InvalidLimit)?;
            effects
                .limits
                .push((key, millis(limit.expires), ByteBuf::from(limit.bytes)));
        }
        effects.attachments = checkpoint
            .attachments
            .into_iter()
            .map(|(id, bytes)| (id, ByteBuf::from(bytes)))
            .collect();
        self.next_reap = self.service.deadline();
        effects.deadline = self.next_reap.map(millis);
        Ok(effects)
    }
}
