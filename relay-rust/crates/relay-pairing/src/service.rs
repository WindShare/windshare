#[cfg(any(test, feature = "hibernation"))]
mod recovery;

use crate::{
    ATTEMPT_BYTES, AttemptId, Error, Event, Frame, Grant, HEADER_BYTES, JoinCommand, JoinEvent,
    Policy, Quotas, RECOVERY_BYTES, ROUTE_BYTES, Reply, Response, SLOT_BYTES, SenderCommand, Slot,
    Socket, SourceBucket, TAG_BYTES, TOKEN_BYTES, Token,
    dirty::Dirty,
    rate::{Joins, Pool, Registrations},
    routing::{Outcome, Receiver, Sender, Shard},
    traffic::Traffic,
};
use alloc::collections::BTreeMap;
use core::time::Duration;

const MAX_REPLY: usize = HEADER_BYTES + size_of::<u32>() + SLOT_BYTES + TOKEN_BYTES;
const MAX_FORWARD: usize = HEADER_BYTES + ROUTE_BYTES + RECOVERY_BYTES;
const MAX_ANSWER: usize = HEADER_BYTES + ATTEMPT_BYTES + TAG_BYTES;

const FIRST_COMMAND: Duration = Duration::from_secs(15);
// Successful renewals are at most one short lease apart. Refusals or
// unrelated traffic must never keep an idle sender socket alive.
const SENDER_IDLE: Duration = Duration::from_secs(60);

enum Lifetime {
    Until(Duration),
    Attempt,
    Closing,
}

enum Endpoint {
    Sender { sender: Sender, grant: Grant },
    Receiver(Receiver),
}

struct Peer {
    source: SourceBucket,
    endpoint: Endpoint,
    lifetime: Lifetime,
}

impl Peer {
    fn device_grant(&self) -> Option<([u8; 16], Duration)> {
        let Endpoint::Sender { grant, .. } = self.endpoint else {
            return None;
        };
        match grant {
            Grant::Device {
                principal,
                valid_until,
            } => Some((principal, valid_until)),
            _ => None,
        }
    }

    fn reap_at(&self) -> Option<Duration> {
        let Lifetime::Until(idle) = self.lifetime else {
            return None;
        };
        // A renewal can extend the idle timer past the device's authority.
        // Keep both clocks independent so revalidation never resets idleness.
        Some(
            self.device_grant()
                .map_or(idle, |(_, until)| idle.min(until)),
        )
    }

    fn check(&self, now: Duration) -> Result<(), Error> {
        match self.lifetime {
            Lifetime::Attempt => Ok(()),
            Lifetime::Until(deadline) if now < deadline => Ok(()),
            _ => Err(Error::Closing),
        }
    }
}

/// One serialized instance per pairing shard.
///
/// Hosts supply a trusted source, absolute time including sleep,
/// and unique socket IDs never reused in this
/// instance. Drain close effects after each operation, in order, after
/// dispatching any returned frame. Report every disconnect, including
/// failed upgrades. No relay connection, queue or traffic budget is shared.
pub struct Service {
    policy: Policy,
    registrations: Pool<Registrations>,
    joins: Pool<Joins>,
    peers: BTreeMap<Socket, Peer>,
    changed: Dirty<Socket>,
    shard: Shard,
    traffic: Traffic,
}

impl Service {
    /// Deferred closes let the host own its writer map without a reentrant
    /// callback into a partially applied shard transition.
    pub fn drain_closed(&mut self) -> impl Iterator<Item = Socket> + '_ {
        self.shard.closed.drain(..)
    }

    /// A signing rotation invalidates socket grants, but the account still
    /// owns its leases and may resume them on a newly authenticated socket.
    pub fn retain_generation(
        &mut self,
        current: Option<windshare_relay_access::trust::Generation>,
    ) {
        for (&socket, peer) in &mut self.peers {
            if let Endpoint::Sender {
                grant: Grant::Account {
                    issuer, generation, ..
                },
                ..
            } = peer.endpoint
                && !current.is_some_and(|key| key.issuer == issuer && key.number == generation)
            {
                peer.lifetime = Lifetime::Closing;
                self.shard.closed.push(socket);
            }
        }
    }

    pub fn is_idle(&self) -> bool {
        self.peers.is_empty() && self.shard.is_empty()
    }

    pub fn new(policy: Policy, quotas: Quotas) -> Self {
        Self {
            policy,
            registrations: Pool::senders(),
            joins: Pool::receivers(),
            peers: BTreeMap::new(),
            changed: Dirty::default(),
            shard: Shard::new(quotas),
            traffic: Traffic::default(),
        }
    }

    /// # Errors
    /// Reject an untrusted identity or exhausted sender pool before upgrade.
    pub fn open_sender(
        &mut self,
        now: Duration,
        socket: Socket,
        source: SourceBucket,
        grant: Grant,
    ) -> Result<(), Error> {
        if self.peers.contains_key(&socket) {
            return Err(Error::DuplicateSocket);
        }
        let owner = self
            .policy
            .admit(now, source, grant)
            .map_err(|_| Error::Forbidden)?;
        self.registrations
            .open(now, source)
            .map_err(Error::Connection)?;
        let sender = Sender::new(socket, owner);
        self.changed.mark(socket);
        self.peers.insert(
            socket,
            Peer {
                source,
                endpoint: Endpoint::Sender { sender, grant },
                lifetime: Lifetime::Until(now.saturating_add(FIRST_COMMAND)),
            },
        );
        Ok(())
    }

    /// # Errors
    /// Reject a duplicate socket or exhausted receiver pool before upgrade.
    pub fn open_receiver(
        &mut self,
        now: Duration,
        socket: Socket,
        source: SourceBucket,
    ) -> Result<(), Error> {
        if self.peers.contains_key(&socket) {
            return Err(Error::DuplicateSocket);
        }
        self.joins.open(now, source).map_err(Error::Connection)?;
        self.changed.mark(socket);
        self.peers.insert(
            socket,
            Peer {
                source,
                endpoint: Endpoint::Receiver(Receiver::new(socket, source)),
                lifetime: Lifetime::Until(now.saturating_add(FIRST_COMMAND)),
            },
        );
        Ok(())
    }

    /// Hosts schedule revalidation from the same grant that survives hibernation.
    pub fn device_grant(&self, socket: Socket) -> Option<([u8; 16], Duration)> {
        self.peers.get(&socket)?.device_grant()
    }

    /// # Errors
    /// Only a fresh verification of the original principal can extend access.
    pub fn refresh(&mut self, now: Duration, socket: Socket, fresh: Grant) -> Result<(), Error> {
        let peer = self.peers.get_mut(&socket).ok_or(Error::UnknownSocket)?;
        peer.check(now)?;
        let Endpoint::Sender { sender, grant } = &mut peer.endpoint else {
            return Err(Error::WrongRole);
        };
        let owner = self
            .policy
            .admit(now, peer.source, fresh)
            .map_err(|_| Error::Forbidden)?;
        if sender.owner != owner {
            return Err(Error::Forbidden);
        }
        *grant = fresh;
        self.changed.mark(socket);
        Ok(())
    }

    /// Supply independent, fresh random slot origins and lease tokens.
    ///
    /// # Errors
    /// A stale route fails only its own request. On backpressure the host may
    /// retry after draining the indicated writer without advancing the route.
    pub fn sender_command(
        &mut self,
        now: Duration,
        socket: Socket,
        command: SenderCommand<'_>,
        issue: impl FnOnce() -> (Slot, Token),
    ) -> Result<Option<Frame>, Error> {
        let peer = self.peers.get_mut(&socket).ok_or(Error::UnknownSocket)?;
        peer.check(now)?;
        let Endpoint::Sender { sender, grant } = &mut peer.endpoint else {
            return Err(Error::WrongRole);
        };
        let (target, event, bytes) = match command {
            SenderCommand::Control(request, control) => {
                if !self.traffic.available(now, socket, MAX_REPLY) {
                    return Err(Error::Backpressure(socket));
                }
                let checked = self.policy.authorize(
                    now,
                    peer.source,
                    *grant,
                    control,
                    &mut self.registrations,
                );
                let reply = self.shard.control(now, sender, request, checked, issue)?;
                // Even a denial consumes this connection's request number.
                self.changed.mark(socket);
                let status = if let Reply::Rejected(reason) = reply {
                    Err(reason)
                } else {
                    peer.lifetime = Lifetime::Until(now.saturating_add(SENDER_IDLE));
                    Ok(())
                };
                (
                    socket,
                    Event::Control(request, status),
                    reply.encode(request),
                )
            }
            SenderCommand::Routed(route, response) => {
                let bound = match response {
                    Response::Deliver(payload) => HEADER_BYTES + payload.0.len(),
                    _ => MAX_ANSWER,
                };
                let available = |peer| self.traffic.available(now, peer, bound);
                match self
                    .shard
                    .respond(now, sender, route, response, available)?
                {
                    Outcome::Send(target, event) => {
                        let trace = match event {
                            JoinEvent::Refused(reason) => Event::Refused(reason),
                            _ => Event::Forwarded(route.attempt),
                        };
                        (target, trace, event.encode())
                    }
                    Outcome::Finished => return Ok(None),
                }
            }
        };
        self.enqueue(now, target, event, bytes).map(Some)
    }

    /// Supply a fresh random attempt ID. A refusal is a terminal frame for
    /// this receiver socket. Completing that write triggers its close.
    ///
    /// # Errors
    /// Invalid socket role or no capacity even for the refusal.
    pub fn join_command(
        &mut self,
        now: Duration,
        socket: Socket,
        command: JoinCommand<'_>,
        issue: impl FnOnce() -> AttemptId,
    ) -> Result<Frame, Error> {
        let peer = self.peers.get_mut(&socket).ok_or(Error::UnknownSocket)?;
        peer.check(now)?;
        let Endpoint::Receiver(receiver) = &mut peer.endpoint else {
            return Err(Error::WrongRole);
        };
        let result = self.joins.check(now, peer.source, command).and_then(|()| {
            self.shard.receive(now, receiver, command, issue, |target| {
                self.traffic.available(now, target, MAX_FORWARD)
            })
        });
        match result {
            Ok(f) => {
                if !matches!(peer.lifetime, Lifetime::Attempt) {
                    self.changed.mark(socket);
                    peer.lifetime = Lifetime::Attempt;
                }
                self.enqueue(
                    now,
                    f.sender,
                    Event::Forwarded(f.route.attempt),
                    f.event.encode(f.route),
                )
            }
            Err(reason) => self.enqueue(
                now,
                socket,
                Event::Refused(reason),
                JoinEvent::Refused(reason).encode(),
            ),
        }
    }

    fn enqueue(
        &mut self,
        now: Duration,
        socket: Socket,
        event: Event,
        bytes: alloc::vec::Vec<u8>,
    ) -> Result<Frame, Error> {
        let frame = self
            .traffic
            .queue(now, socket, event, bytes)
            .ok_or(Error::Backpressure(socket))?;
        if matches!(event, Event::Refused(_))
            && let Some(peer) = self.peers.get_mut(&socket)
        {
            peer.lifetime = Lifetime::Closing;
        }
        Ok(frame)
    }

    pub fn written(&mut self, frame: Frame) {
        if matches!(frame.event(), Event::Refused(_)) && self.peers.contains_key(&frame.socket()) {
            self.shard.closed.push(frame.socket());
        }
        self.traffic.complete(frame);
    }

    /// # Errors
    /// Teardown is final even if the sender cannot accept a departure notice.
    /// Its handshake deadline remains the fallback in that case.
    pub fn disconnect(&mut self, now: Duration, socket: Socket) -> Result<Option<Frame>, Error> {
        let Some(peer) = self.peers.remove(&socket) else {
            return Ok(None);
        };
        self.traffic.disconnect(socket);
        self.changed.forget(&socket);
        match peer.endpoint {
            Endpoint::Sender { sender, .. } => {
                self.registrations.close(now, peer.source);
                self.shard.disconnect_sender(sender);
                Ok(None)
            }
            Endpoint::Receiver(receiver) => {
                let departure = self.shard.disconnect_receiver(now, receiver);
                self.joins.close(now, peer.source);
                let Some(f) = departure else {
                    return Ok(None);
                };
                self.enqueue(
                    now,
                    f.sender,
                    Event::Forwarded(f.route.attempt),
                    f.event.encode(f.route),
                )
                .map(Some)
            }
        }
    }

    /// Earliest absolute deadline for `reap`. Hosts retaining source history
    /// independently also schedule the expiry of their own durable rows.
    pub fn deadline(&self) -> Option<Duration> {
        self.peers
            .values()
            .filter_map(Peer::reap_at)
            .chain(self.shard.deadline())
            .min()
    }

    pub fn reap(&mut self, now: Duration) {
        self.shard.reap(now);
        for (&socket, peer) in &mut self.peers {
            if peer.reap_at().is_some_and(|deadline| now >= deadline) {
                peer.lifetime = Lifetime::Closing;
                self.shard.closed.push(socket);
            }
        }
    }
}

#[cfg(test)]
#[path = "service_tests.rs"]
mod tests;
