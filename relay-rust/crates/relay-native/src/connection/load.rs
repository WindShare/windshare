//! Count the deciding gate once per failed attempt, even when several limits
//! apply. A successful sender handover never reaches the refusal recorder.
use super::{
    CapacityTier, ConnectionLimits, Refusal,
    admission::admission_limit,
    pools::{Pool, Pools, Usage, public_sender_limit},
};
use serde::Serialize;
use windshare_relay_core::handshake::ConnectionRole;

#[derive(Clone, Copy, Debug, Default)]
pub(super) struct RefusalCounts {
    global: Pools<u64>,
    source: Pools<u64>,
    public_senders: u64,
    public_receivers: u64,
    attempt_rate: u64,
}

impl RefusalCounts {
    pub(super) fn record(&mut self, reason: Refusal) {
        match reason {
            Refusal::Global(pool) => self.global[pool] += 1,
            Refusal::Source(pool) => self.source[pool] += 1,
            Refusal::PublicCeiling(ConnectionRole::Sender) => self.public_senders += 1,
            Refusal::PublicCeiling(ConnectionRole::Receiver) => self.public_receivers += 1,
            Refusal::AttemptRate => self.attempt_rate += 1,
            // A wiring failure says nothing about available capacity.
            Refusal::ShareMismatch => {}
        }
    }
}

#[derive(Clone, Copy, Debug, Serialize)]
pub struct ScopeSnapshot {
    pub limit: u64,
    pub standard_limit: u64,
    pub anonymous_limit: u64,
    pub refusals: u64,
}

impl ScopeSnapshot {
    const fn new(limit: usize, refusals: u64) -> Self {
        Self {
            limit: limit as u64,
            standard_limit: admission_limit(limit, CapacityTier::Standard) as u64,
            anonymous_limit: admission_limit(limit, CapacityTier::Anonymous) as u64,
            refusals,
        }
    }
}

#[derive(Clone, Copy, Debug, Serialize)]
pub struct PoolSnapshot {
    pub in_use: u64,
    pub global: ScopeSnapshot,
    pub source: ScopeSnapshot,
}

impl PoolSnapshot {
    pub const fn refusals(&self) -> u64 {
        self.global.refusals + self.source.refusals
    }
}

#[derive(Clone, Copy, Debug, Serialize)]
pub struct PublicSnapshot {
    pub senders: u64,
    pub receivers: u64,
    pub limit: u64,
    pub sender_limit: u64,
    pub sender_threshold: u64,
    pub sender_refusals: u64,
    pub receiver_refusals: u64,
}

impl PublicSnapshot {
    pub const fn refusals(&self) -> u64 {
        self.sender_refusals + self.receiver_refusals
    }
}

#[derive(Clone, Copy, Debug, Serialize)]
pub struct HttpSnapshot {
    pub in_use: usize,
    pub limit: usize,
    pub refusals: u64,
}

#[derive(Clone, Copy, Debug, Serialize)]
pub struct ConnectionSnapshot {
    pub http: HttpSnapshot,
    pub senders: PoolSnapshot,
    pub receivers: PoolSnapshot,
    pub controls: PoolSnapshot,
    pub attempt_rate_refusals: u64,
    pub public: Option<PublicSnapshot>,
}

impl ConnectionSnapshot {
    pub(super) fn new(
        http: HttpSnapshot,
        limits: ConnectionLimits,
        total: Usage,
        public_limit: usize,
        public: Usage,
        refusals: RefusalCounts,
    ) -> Self {
        let load = |pool: Pool| {
            let (global, source) = pool.limits(limits);
            PoolSnapshot {
                in_use: total[pool] as u64,
                global: ScopeSnapshot::new(global, refusals.global[pool]),
                source: ScopeSnapshot::new(source, refusals.source[pool]),
            }
        };
        Self {
            http,
            senders: load(Pool::Sender),
            receivers: load(Pool::Receiver),
            controls: load(Pool::Control),
            attempt_rate_refusals: refusals.attempt_rate,
            public: (public_limit < usize::MAX).then(|| PublicSnapshot {
                senders: public.senders as u64,
                receivers: public.receivers as u64,
                limit: public_limit as u64,
                sender_limit: public_sender_limit(public_limit) as u64,
                sender_threshold: public.threshold(Pool::Sender, public_limit) as u64,
                sender_refusals: refusals.public_senders,
                receiver_refusals: refusals.public_receivers,
            }),
        }
    }
}
