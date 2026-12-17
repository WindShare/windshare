//! Global and source capacity stay with every task that can retain socket resources.
use super::{
    ConnectionLimits,
    handover::{self, Senders},
    pools::{Pool, Slot, Usage, public_sender_limit},
};
use crate::node::access::Bearer;
use anyhow::{Result, anyhow};
use std::{
    collections::BTreeMap,
    fmt,
    net::IpAddr,
    sync::{Arc, Mutex, OnceLock},
};
use windshare_relay_access::usage::{ConnectionLoad, PoolLoad, PublicConnectionLoad};
use windshare_relay_core::{
    clock::UnixMillis,
    handshake::Initiation,
    identifiers::ShareId,
    lifecycle::ConnectionRef,
    share::{AttemptLimiter, AttemptRate},
};

const OWNER_CAPACITY_DIVISOR: u32 = 8;
const AUTHENTICATED_CAPACITY_DIVISOR: u32 = 8;

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum AdmissionPriority {
    Anonymous,
    Authenticated,
    Owner,
}

const fn admission_limit(total: usize, priority: AdmissionPriority) -> usize {
    let owner = total / OWNER_CAPACITY_DIVISOR as usize;
    let authenticated = total / AUTHENTICATED_CAPACITY_DIVISOR as usize;
    match priority {
        AdmissionPriority::Owner => total,
        AdmissionPriority::Authenticated => total - owner,
        AdmissionPriority::Anonymous => total - owner - authenticated,
    }
}

const fn attempt_reserve(burst: u32, priority: AdmissionPriority) -> u32 {
    let owner = burst / OWNER_CAPACITY_DIVISOR;
    let authenticated = burst / AUTHENTICATED_CAPACITY_DIVISOR;
    match priority {
        AdmissionPriority::Owner => 0,
        AdmissionPriority::Authenticated => owner,
        AdmissionPriority::Anonymous => owner + authenticated,
    }
}

pub struct Capacity {
    limits: ConnectionLimits,
    pub(crate) access: OnceLock<crate::node::access::Service>,
    state: Mutex<State>,
}

struct State {
    public: Usage,
    refusals: Usage,
    attempt_rate_refusals: u64,
    public_refusals: u64,
    senders: Senders,
    total: Usage,
    sources: BTreeMap<IpAddr, Usage>,
    attempts: AttemptLimiter,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Refusal {
    Global(Pool),
    Source(Pool),
    PublicCeiling,
    AttemptRate,
}

impl fmt::Display for Refusal {
    fn fmt(&self, formatter: &mut fmt::Formatter<'_>) -> fmt::Result {
        formatter.write_str(match self {
            Self::Global(Pool::Control) => "global_control_capacity",
            Self::Source(Pool::Control) => "source_control_capacity",
            Self::Global(Pool::Sender) => "global_sender_capacity",
            Self::Source(Pool::Sender) => "source_sender_capacity",
            Self::Global(Pool::Receiver) => "global_receiver_capacity",
            Self::Source(Pool::Receiver) => "source_receiver_capacity",
            Self::PublicCeiling => "public_connection_limit",
            Self::AttemptRate => "connection_attempt_rate",
        })
    }
}

impl std::error::Error for Refusal {}

pub struct Admission {
    pub(crate) usage: crate::node::usage::Meter,
    priority: AdmissionPriority,
    capacity: Arc<Capacity>,
    source: IpAddr,
    share: ShareId,
    pub(super) connection: ConnectionRef,
    slot: Mutex<Slot>,
    bearer: OnceLock<Bearer>,
    share_attribution: Arc<OnceLock<windshare_relay_access::Attribution>>,
}

impl Capacity {
    pub fn new(
        limits: ConnectionLimits,
        attempts: AttemptRate,
        now: UnixMillis,
    ) -> Result<Arc<Self>> {
        limits.validate()?;
        Ok(Arc::new(Self {
            limits,
            access: OnceLock::new(),
            state: Mutex::new(State {
                public: Usage::default(),
                refusals: Usage::default(),
                attempt_rate_refusals: 0,
                public_refusals: 0,
                senders: Senders::default(),
                total: Usage::default(),
                sources: BTreeMap::new(),
                attempts: AttemptLimiter::new(attempts, now)
                    .map_err(|error| anyhow!("invalid ingress rate: {error:?}"))?,
            }),
        }))
    }

    fn public_limit(&self) -> usize {
        self.access
            .get()
            .map_or(usize::MAX, crate::node::access::Service::public_connections)
    }

    pub(crate) fn snapshot(&self) -> ConnectionLoad {
        // Read the node policy ceiling before locking state to avoid nesting RwLock inside Mutex.
        let public_limit = self.public_limit();
        let state = self.state.lock().expect("admission lock");
        let load = |pool: Pool| {
            let (limit, _) = pool.limits(self.limits);
            PoolLoad {
                in_use: state.total[pool] as u64,
                limit: limit as u64,
                authenticated_limit: admission_limit(limit, AdmissionPriority::Authenticated)
                    as u64,
                refusals: state.refusals[pool] as u64,
            }
        };
        let public = (public_limit < usize::MAX).then(|| PublicConnectionLoad {
            senders: state.public.senders as u64,
            receivers: state.public.receivers as u64,
            limit: public_limit as u64,
            sender_limit: public_sender_limit(public_limit) as u64,
            refusals: state.public_refusals,
        });
        ConnectionLoad {
            senders: load(Pool::Sender),
            receivers: load(Pool::Receiver),
            controls: load(Pool::Control),
            attempt_rate_refusals: state.attempt_rate_refusals,
            public,
        }
    }

    pub fn accept(
        self: &Arc<Self>,
        source: IpAddr,
        share: ShareId,
        connection: ConnectionRef,
        now: UnixMillis,
        priority: AdmissionPriority,
    ) -> Result<Arc<Admission>, Refusal> {
        let source = source.to_canonical();
        let mut state = self.state.lock().expect("admission lock");
        state
            .accept(self.limits, source, now, priority)
            .inspect_err(|reason| {
                match reason {
                    Refusal::AttemptRate => state.attempt_rate_refusals += 1,
                    _ => state.refusals.controls += 1,
                }
                tracing::debug!(
                    event = "connection_admission_refused",
                    ?connection,
                    ?share,
                    %source,
                    ?priority,
                    %reason
                );
            })?;
        drop(state);
        tracing::debug!(
            event = "control_connection_admitted",
            ?connection,
            ?share,
            %source,
            ?priority
        );
        Ok(Arc::new(Admission {
            usage: crate::node::usage::Meter::default(),
            priority,
            capacity: Arc::clone(self),
            source,
            share,
            connection,
            slot: Mutex::new(Slot::Control),
            bearer: OnceLock::new(),
            share_attribution: Arc::new(OnceLock::new()),
        }))
    }
}

impl State {
    fn accept(
        &mut self,
        limits: ConnectionLimits,
        source: IpAddr,
        now: UnixMillis,
        priority: AdmissionPriority,
    ) -> Result<(), Refusal> {
        if self.total.controls >= admission_limit(limits.controls, priority) {
            return Err(Refusal::Global(Pool::Control));
        }
        if self
            .sources
            .get(&source)
            .copied()
            .unwrap_or_default()
            .controls
            >= admission_limit(limits.controls_per_source, priority)
        {
            return Err(Refusal::Source(Pool::Control));
        }
        let reserve = attempt_reserve(self.attempts.burst(), priority);
        if !self.attempts.attempt_with_reserve(now, reserve) {
            return Err(Refusal::AttemptRate);
        }
        self.total.controls += 1;
        self.sources.entry(source).or_default().controls += 1;
        Ok(())
    }

    fn promote(
        &mut self,
        admission: &Admission,
        intent: &Initiation,
        public_limit: usize,
    ) -> Result<Slot, Refusal> {
        let source = admission.source;
        let priority = admission.priority;
        let limits = admission.capacity.limits;
        let slot = match intent {
            Initiation::Register(init) => Slot::Sender(init.registration().route().share_id()),
            Initiation::Join(_) => Slot::Receiver,
            Initiation::Stop(_) => return Ok(Slot::Control),
        };
        let pool = slot.pool();
        let local = *self.sources.get(&source).expect("admitted source");
        let (global_limit, source_limit) = pool.limits(limits);
        let source_cap = admission_limit(source_limit, priority);
        let check = if priority != AdmissionPriority::Owner
            && self.public[pool] >= self.public.threshold(pool, public_limit)
        {
            Err(Refusal::PublicCeiling)
        } else if self.total[pool] >= admission_limit(global_limit, priority) {
            Err(Refusal::Global(pool))
        } else if local[pool] >= source_cap {
            Err(Refusal::Source(pool))
        } else {
            Ok(())
        };
        if let Err(reason) = check {
            if let Initiation::Register(init) = intent
                && self
                    .senders
                    .try_handover(admission, init, limits, local.senders, source_cap)
            {
                tracing::debug!(
                    event = "sender_handover_admitted",
                    connection = ?admission.connection,
                    share = ?admission.share,
                    %source
                );
                return Ok(slot);
            }
            return Err(reason);
        }
        if let Initiation::Register(init) = intent {
            self.senders.insert(admission, init);
        }
        let local = self.sources.get_mut(&source).expect("admitted source");
        if priority != AdmissionPriority::Owner {
            self.public[pool] += 1;
        }
        self.total[pool] += 1;
        local[pool] += 1;
        self.total.controls -= 1;
        local.controls -= 1;
        Ok(slot)
    }

    fn release(&mut self, admission: &Admission, slot: Slot) {
        match slot {
            Slot::Sender(share) => match self.senders.release(share, admission.connection) {
                handover::Release::Pool { source, pool } => {
                    self.release_pool(source, admission.priority, pool);
                }
                handover::Release::Transfer {
                    old_source,
                    new_source,
                } => {
                    self.release_pool(new_source, admission.priority, Pool::Control);
                    if old_source != new_source {
                        self.decrement_source(old_source, Pool::Sender);
                        self.sources.entry(new_source).or_default().senders += 1;
                    }
                }
            },
            _ => self.release_pool(admission.source, admission.priority, slot.pool()),
        }
    }

    fn release_pool(&mut self, source: IpAddr, priority: AdmissionPriority, pool: Pool) {
        if pool != Pool::Control && priority != AdmissionPriority::Owner {
            self.public[pool] -= 1;
        }
        self.total[pool] -= 1;
        self.decrement_source(source, pool);
    }

    fn decrement_source(&mut self, source: IpAddr, pool: Pool) {
        let usage = self.sources.get_mut(&source).expect("admitted source");
        usage[pool] -= 1;
        if *usage == Usage::default() {
            self.sources.remove(&source);
        }
    }
}

impl Admission {
    pub const fn priority(&self) -> AdmissionPriority {
        self.priority
    }

    pub(crate) fn set_bearer(&self, bearer: Bearer) {
        let _ = self.bearer.set(bearer);
    }
    pub(crate) fn bearer(&self) -> Option<&Bearer> {
        self.bearer.get()
    }
    pub(crate) fn share_attribution(&self) -> Arc<OnceLock<windshare_relay_access::Attribution>> {
        Arc::clone(&self.share_attribution)
    }
    pub const fn source(&self) -> IpAddr {
        self.source
    }

    pub fn inspect(&self, frame: &[u8]) -> Result<(), Refusal> {
        // The kernel owns authentication and ordering. Once promoted, even a
        // conflicting second initiation cannot reclassify a live transport.
        let Ok(intent @ (Initiation::Register(_) | Initiation::Join(_))) =
            Initiation::decode(frame)
        else {
            return Ok(());
        };
        // Never reserve sender/receiver capacity or pollute handover tracking for
        // a frame addressed to another share; let the bound share actor reject it.
        let target_share = match &intent {
            Initiation::Register(init) => init.registration().route().share_id(),
            Initiation::Join(join) => join.share_id(),
            Initiation::Stop(_) => unreachable!(),
        };
        if target_share != self.share {
            return Ok(());
        }
        let mut slot = self.slot.lock().expect("admission lock");
        if !matches!(*slot, Slot::Control) {
            return Ok(());
        }
        let pool = match intent {
            Initiation::Register(_) => Pool::Sender,
            _ => Pool::Receiver,
        };
        let public_limit = self.capacity.public_limit();
        let mut state = self.capacity.state.lock().expect("admission lock");
        *slot = state.promote(self, &intent, public_limit).inspect_err(|reason| {
            match reason {
                Refusal::PublicCeiling => state.public_refusals += 1,
                _ => state.refusals[pool] += 1,
            }
            tracing::debug!(event = "connection_admission_refused", connection = ?self.connection,
                share = ?self.share, source = %self.source, priority = ?self.priority, ?pool, %reason);
        })?;
        drop(state);
        drop(slot);
        tracing::debug!(event = "connection_role_admitted", connection = ?self.connection,
            share = ?self.share, source = %self.source, priority = ?self.priority, ?pool);
        Ok(())
    }
}

impl Drop for Admission {
    fn drop(&mut self) {
        let slot = *self.slot.get_mut().expect("admission lock");
        self.capacity
            .state
            .lock()
            .expect("admission lock")
            .release(self, slot);
        tracing::debug!(
            event = "connection_admission_released",
            connection = ?self.connection,
            share = ?self.share,
            source = %self.source,
            priority = ?self.priority,
            ?slot
        );
    }
}

#[cfg(test)]
#[path = "admission_priority_tests.rs"]
mod priority_tests;
#[cfg(test)]
#[path = "admission_role_tests.rs"]
mod role_tests;
#[cfg(test)]
#[path = "admission_tests.rs"]
mod tests;
