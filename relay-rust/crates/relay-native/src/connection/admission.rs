//! Global and source capacity stay with every task that can retain socket resources.
use super::{
    ConnectionLimits,
    handover::{HandoverBudget, HandoverScope, SenderLease, Senders},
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
    identifiers::ShareId,
    lifecycle::ConnectionRef,
    registration::RegistrationMode,
    share::{AttemptLimiter, AttemptRate, RoleRequest},
};

const OWNER_CAPACITY_DIVISOR: u32 = 8;
const AUTHENTICATED_CAPACITY_DIVISOR: u32 = 8;

/// A capacity tier. During upgrade an authenticated share can sponsor a
/// handshake at the middle tier without authenticating the caller.
#[derive(Clone, Copy, Debug, Eq, Ord, PartialEq, PartialOrd)]
pub enum AdmissionPriority {
    Anonymous,
    Authenticated,
    Owner,
}

pub(super) const fn admission_limit(total: usize, priority: AdmissionPriority) -> usize {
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
    refusals: RefusalCounts,
    senders: Senders,
    total: Usage,
    sources: BTreeMap<IpAddr, Usage>,
    attempts: AttemptLimiter,
}

#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
struct RefusalCounts {
    senders: u64,
    receivers: u64,
    controls: u64,
    attempt_rate: u64,
    public: u64,
}

impl RefusalCounts {
    const fn record(&mut self, reason: Refusal) {
        match reason {
            Refusal::Global(Pool::Sender) | Refusal::Source(Pool::Sender) => self.senders += 1,
            Refusal::Global(Pool::Receiver) | Refusal::Source(Pool::Receiver) => {
                self.receivers += 1;
            }
            Refusal::Global(Pool::Control) | Refusal::Source(Pool::Control) => self.controls += 1,
            Refusal::AttemptRate => self.attempt_rate += 1,
            Refusal::PublicCeiling => self.public += 1,
            // ShareMismatch is a defensive wiring invariant failure, not a capacity refusal.
            Refusal::ShareMismatch => {}
        }
    }

    const fn for_pool(self, pool: Pool) -> u64 {
        match pool {
            Pool::Control => self.controls,
            Pool::Sender => self.senders,
            Pool::Receiver => self.receivers,
        }
    }
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Refusal {
    Global(Pool),
    Source(Pool),
    PublicCeiling,
    AttemptRate,
    ShareMismatch,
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
            Self::ShareMismatch => "share_mismatch",
        })
    }
}

impl std::error::Error for Refusal {}

pub struct Admission {
    pub(crate) usage: crate::node::usage::Meter,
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
                refusals: RefusalCounts::default(),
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
                anonymous_limit: admission_limit(limit, AdmissionPriority::Anonymous) as u64,
                refusals: state.refusals.for_pool(pool),
            }
        };
        let public = (public_limit < usize::MAX).then(|| PublicConnectionLoad {
            senders: state.public.senders as u64,
            receivers: state.public.receivers as u64,
            limit: public_limit as u64,
            sender_limit: public_sender_limit(public_limit) as u64,
            refusals: state.refusals.public,
        });
        ConnectionLoad {
            senders: load(Pool::Sender),
            receivers: load(Pool::Receiver),
            controls: load(Pool::Control),
            attempt_rate_refusals: state.refusals.attempt_rate,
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
            .inspect_err(|&reason| {
                state.refusals.record(reason);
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
            capacity: Arc::clone(self),
            source,
            share,
            connection,
            slot: Mutex::new(Slot {
                pool: Pool::Control,
                priority,
            }),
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
        request: RoleRequest<'_>,
        priority: AdmissionPriority,
        public_limit: usize,
    ) -> Result<Slot, Refusal> {
        let source = admission.source;
        let limits = admission.capacity.limits;
        let pool = match request {
            RoleRequest::Sender { .. } => Pool::Sender,
            RoleRequest::Receiver => Pool::Receiver,
        };
        let sender_lease = SenderLease {
            connection: admission.connection,
            source,
            priority,
        };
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
        let handover = match check {
            Ok(()) => None,
            Err(reason) => {
                if let RoleRequest::Sender {
                    mode: RegistrationMode::Resume,
                    registration,
                } = request
                    && let Some(scope) = self.senders.try_handover(
                        sender_lease,
                        *registration,
                        HandoverBudget {
                            limits,
                            public_limit,
                            new_source_senders: local.senders,
                            new_source_sender_limit: source_cap,
                        },
                    )
                {
                    tracing::debug!(
                        event = "sender_handover_admitted",
                        connection = ?admission.connection,
                        share = ?admission.share,
                        %source,
                        ?priority,
                        ?scope,
                        overlaps = self.senders.overlaps()
                    );
                    Some(scope)
                } else {
                    return Err(reason);
                }
            }
        };
        if handover.is_none()
            && let RoleRequest::Sender { registration, .. } = request
        {
            self.senders.insert(sender_lease, *registration);
        }
        let local = self.sources.get_mut(&source).expect("admitted source");
        match handover {
            None => {
                if priority != AdmissionPriority::Owner {
                    self.public[pool] += 1;
                }
                self.total[pool] += 1;
                local[pool] += 1;
            }
            Some(HandoverScope::SameSource) => {}
            Some(HandoverScope::CrossSource) => {
                // Only cross-IP roaming charges the destination source immediately
                // so per-source limits remain exact regardless of close order.
                local[pool] += 1;
            }
        }
        self.total.controls -= 1;
        local.controls -= 1;
        Ok(Slot { pool, priority })
    }

    fn release(&mut self, admission: &Admission, slot: Slot) {
        match slot.pool {
            Pool::Sender => {
                let charge = self.senders.release(admission.share, admission.connection);
                if charge.public {
                    self.public.senders -= 1;
                }
                if charge.total {
                    self.total.senders -= 1;
                }
                if let Some(source) = charge.source {
                    debug_assert_eq!(source, admission.source);
                    self.decrement_source(source, Pool::Sender);
                }
            }
            pool @ (Pool::Control | Pool::Receiver) => {
                if pool == Pool::Receiver && slot.priority != AdmissionPriority::Owner {
                    self.public[pool] -= 1;
                }
                self.total[pool] -= 1;
                self.decrement_source(admission.source, pool);
            }
        }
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
    pub fn priority(&self) -> AdmissionPriority {
        self.slot.lock().expect("admission lock").priority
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
    pub(crate) fn retain_share_attribution(
        &self,
        attribution: windshare_relay_access::Attribution,
    ) {
        let _ = self.share_attribution.set(attribution);
    }
    pub const fn share(&self) -> ShareId {
        self.share
    }
    pub const fn source(&self) -> IpAddr {
        self.source
    }

    /// Promote a lifecycle-validated connection from the control pool into its
    /// long-lived sender or receiver pool. Called exclusively through `RoleGate`
    /// so unauthenticated frames, absent-share probes, and `STOP` stay in control.
    pub fn promote_role(
        &self,
        request: RoleRequest<'_>,
        priority: AdmissionPriority,
    ) -> Result<(), Refusal> {
        if let RoleRequest::Sender { registration, .. } = request
            && registration.route().share_id() != self.share
        {
            // Lifecycle validates share identity before RoleGate; fail closed so a
            // wiring bug cannot promote in relay-core while retaining a control slot here.
            tracing::warn!(
                event = "connection_role_share_mismatch",
                connection = ?self.connection,
                share = ?self.share,
                registration_share = ?registration.route().share_id(),
                source = %self.source,
                ?priority,
            );
            return Err(Refusal::ShareMismatch);
        }
        let mut slot = self.slot.lock().expect("admission lock");
        if slot.pool != Pool::Control {
            return Ok(());
        }
        let control_priority = slot.priority;
        let public_limit = self.capacity.public_limit();
        let mut state = self.capacity.state.lock().expect("admission lock");
        *slot = state.promote(self, request, priority, public_limit).inspect_err(|&reason| {
            state.refusals.record(reason);
            tracing::debug!(event = "connection_admission_refused", connection = ?self.connection,
                share = ?self.share, source = %self.source, ?control_priority, ?priority, pool = ?request.role(), %reason);
        })?;
        drop(state);
        drop(slot);
        tracing::debug!(event = "connection_role_admitted", connection = ?self.connection,
            share = ?self.share, source = %self.source, ?control_priority, ?priority, pool = ?request.role());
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
            priority = ?slot.priority,
            pool = ?slot.pool
        );
    }
}

#[cfg(test)]
#[path = "admission_handover_tests.rs"]
mod handover_tests;
#[cfg(test)]
#[path = "admission_priority_tests.rs"]
mod priority_tests;
#[cfg(test)]
#[path = "admission_role_tests.rs"]
mod role_tests;
#[cfg(test)]
#[path = "admission_tests.rs"]
mod tests;
