use super::{NodeHeartbeat, REPORT_STALE_SECONDS};
use serde::{Deserialize, Serialize};
use std::num::NonZeroU64;
use windshare_relay_access::usage::{
    ConnectionLoad, EGRESS_WINDOW_SECONDS, Load, REPORT_INTERVAL_SECONDS,
};

// Early retries are poor samples with second-resolution clocks.
const MIN_SAMPLE_SECONDS: u64 = REPORT_INTERVAL_SECONDS / 2;
// Allow one native report timeout (8 s) plus rounding of the two timestamps.
const MAX_SAMPLE_DRIFT_SECONDS: u64 = 10;

// Retries and out-of-order counters refresh live status but cannot contribute
// gauges, peaks or traffic a second time.
#[derive(Clone, Copy, Debug, Serialize, Deserialize)]
pub enum RelayReceipt {
    Sample(RelaySample),
    Liveness {
        node: [u8; 32],
        reported_at: u64,
        previous_reported_at: Option<u64>,
    },
}

impl RelayReceipt {
    pub fn identity(self) -> ([u8; 32], u64) {
        match self {
            Self::Sample(sample) => (sample.node, sample.reported_at),
            Self::Liveness {
                node, reported_at, ..
            } => (node, reported_at),
        }
    }

    // Only the status transaction sees the heartbeat it replaces. A collector
    // waking on this request can no longer read that timestamp from storage.
    pub fn previous_reported_at(self) -> Option<u64> {
        match self {
            Self::Sample(sample) => sample.previous_reported_at,
            Self::Liveness {
                previous_reported_at,
                ..
            } => previous_reported_at,
        }
    }

    pub fn sample(self) -> Option<RelaySample> {
        match self {
            Self::Sample(sample) => Some(sample),
            Self::Liveness { .. } => None,
        }
    }
}

/// Snapshot the enrolled capacity alongside the counters. Resizing the relay
/// later must not change the interpretation of an earlier observation.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize, Deserialize)]
pub struct RelaySample {
    pub node: [u8; 32],
    pub created_at: u64,
    pub reported_at: u64,
    pub previous_reported_at: Option<u64>,
    pub capacity_mbps: u32,
    pub active_sessions: u64,
    pub resident_shares: u64,
    pub peak_5s_egress_bps: Option<u64>,
    pub pool_full: Option<bool>,
    pub interval: Option<LoadInterval>,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize, Deserialize)]
pub struct LoadInterval {
    pub seconds: NonZeroU64,
    pub egress_bytes: u64,
    pub admission_refusals: u64,
    pub connection_refusals: Option<ConnectionRefusals>,
}

impl LoadInterval {
    pub fn average_egress_bps(self) -> u64 {
        average_bps(self.egress_bytes, self.seconds)
    }
}

#[derive(Clone, Copy)]
pub(super) enum Observation {
    Retry,
    OutOfOrder { sampled_through: u64 },
    Accepted { interval: Option<LoadInterval> },
}

impl Observation {
    pub(super) fn relay_receipt(
        self,
        node: [u8; 32],
        capacity_mbps: Option<u32>,
        heartbeat: &NodeHeartbeat,
        previous_reported_at: Option<u64>,
        peak_5s_egress_bps: Option<u64>,
    ) -> Option<RelayReceipt> {
        let capacity_mbps = capacity_mbps?;
        let Self::Accepted { interval } = self else {
            return Some(RelayReceipt::Liveness {
                node,
                reported_at: heartbeat.reported_at,
                previous_reported_at,
            });
        };
        // A completed window can straddle two statuses, so only the process
        // total bounds it. A bad gauge must not cost a usable heartbeat.
        let peak_5s_egress_bps = peak_5s_egress_bps.filter(|&bps| {
            bps <= average_bps(
                heartbeat.load.wire_bytes,
                NonZeroU64::new(EGRESS_WINDOW_SECONDS).unwrap(),
            )
        });
        Some(RelayReceipt::Sample(RelaySample {
            node,
            created_at: heartbeat.created_at,
            reported_at: heartbeat.reported_at,
            previous_reported_at,
            capacity_mbps,
            active_sessions: heartbeat.load.active_sessions,
            resident_shares: heartbeat.load.resident_shares,
            peak_5s_egress_bps,
            pool_full: heartbeat.load.connections.as_deref().map(pool_full),
            interval,
        }))
    }
}

// A refusal can also mean a per-source or reserved-capacity limit. Only a
// physical ceiling observed at the heartbeat counts as a full pool.
fn pool_full(load: &ConnectionLoad) -> bool {
    [load.senders, load.receivers, load.controls]
        .iter()
        .any(|pool| pool.limit != 0 && pool.in_use >= pool.limit)
        || load.public.is_some_and(|pool| {
            (pool.limit != 0 && pool.senders.saturating_add(pool.receivers) >= pool.limit)
                || (pool.sender_limit != 0 && pool.senders >= pool.sender_limit)
        })
}

impl NodeHeartbeat {
    pub(super) fn observe(&self, previous: &Self, sampled_through: Option<u64>) -> Observation {
        // An identical retransmission cannot introduce older counters. Leave
        // the baseline usable for the next regular heartbeat.
        if self.created_at == previous.created_at
            && sampled_through.is_none()
            && self.reported_at >= previous.reported_at
            && self.build == previous.build
            && self.load == previous.load
        {
            return Observation::Retry;
        }
        // Liveness follows the latest receipt, even when that replaces the row
        // with older counters. Do not reuse that row as an interval baseline.
        let through = sampled_through.unwrap_or(previous.created_at);
        if self.reported_at < previous.reported_at || self.created_at <= through {
            return Observation::OutOfOrder {
                sampled_through: through.max(self.created_at),
            };
        }
        let interval = if sampled_through.is_none() {
            previous.interval_until(self)
        } else {
            None
        };
        Observation::Accepted { interval }
    }
}

// Listener counters share one lifetime, but the listener may start after
// reporting and its public ceiling can be enabled or removed at runtime.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Deserialize, Serialize)]
pub struct ConnectionRefusals {
    pub senders: u64,
    pub receivers: u64,
    pub controls: u64,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub attempt_rate: Option<u64>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub public: Option<u64>,
}

impl ConnectionRefusals {
    fn between(previous: &ConnectionLoad, current: &ConnectionLoad) -> Option<Self> {
        Some(Self {
            senders: current
                .senders
                .refusals
                .checked_sub(previous.senders.refusals)?,
            receivers: current
                .receivers
                .refusals
                .checked_sub(previous.receivers.refusals)?,
            controls: current
                .controls
                .refusals
                .checked_sub(previous.controls.refusals)?,
            attempt_rate: match previous
                .attempt_rate_refusals
                .zip(current.attempt_rate_refusals)
            {
                Some((before, after)) => Some(after.checked_sub(before)?),
                None => None,
            },
            public: match previous.public.zip(current.public) {
                Some((before, after)) => Some(after.refusals.checked_sub(before.refusals)?),
                None => None,
            },
        })
    }

    fn consistent_with(self, current: &ConnectionLoad) -> bool {
        // These counters and the broader admission total are sampled separately.
        // Only the matching cumulative counter bounds each delta.
        self.senders <= current.senders.refusals
            && self.receivers <= current.receivers.refusals
            && self.controls <= current.controls.refusals
            && self
                .attempt_rate
                .is_none_or(|n| current.attempt_rate_refusals.is_some_and(|v| n <= v))
            && self
                .public
                .is_none_or(|n| current.public.is_some_and(|p| n <= p.refusals))
    }
}

// The console projection rounds rates. Monitoring replays the original
// receipt, since the byte delta cannot be recovered from that rate.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Deserialize, Serialize)]
pub struct IntervalReport {
    pub seconds: NonZeroU64,
    pub average_egress_bps: u64,
    pub admission_refusals: u64,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub connection_refusals: Option<ConnectionRefusals>,
}

impl From<LoadInterval> for IntervalReport {
    fn from(interval: LoadInterval) -> Self {
        Self {
            seconds: interval.seconds,
            average_egress_bps: interval.average_egress_bps(),
            admission_refusals: interval.admission_refusals,
            connection_refusals: interval.connection_refusals,
        }
    }
}

impl IntervalReport {
    pub(super) fn consistent_with(self, load: &Load) -> bool {
        // No interval delta can exceed the counters for the entire process.
        (MIN_SAMPLE_SECONDS..=REPORT_STALE_SECONDS).contains(&self.seconds.get())
            && self.admission_refusals <= load.admission_refusals
            && self.average_egress_bps <= average_bps(load.wire_bytes, self.seconds)
            && self.connection_refusals.is_none_or(|counts| {
                load.connections
                    .as_deref()
                    .is_some_and(|pools| counts.consistent_with(pools))
            })
    }
}

fn average_bps(bytes: u64, seconds: NonZeroU64) -> u64 {
    // Keep zero exclusive to idle intervals, even below one bit per second.
    let bits = u128::from(bytes) * u128::from(u8::BITS);
    u64::try_from(bits.div_ceil(u128::from(seconds.get()))).unwrap_or(u64::MAX)
}

impl NodeHeartbeat {
    pub(crate) fn interval_until(&self, next: &Self) -> Option<LoadInterval> {
        // Counters are sampled on the node. Check elapsed time on both clocks
        // without requiring their absolute timestamps to agree.
        let elapsed = next.created_at.checked_sub(self.created_at)?;
        let receipts = next.reported_at.checked_sub(self.reported_at)?;
        let window = MIN_SAMPLE_SECONDS..=REPORT_STALE_SECONDS;
        if !window.contains(&elapsed)
            || !window.contains(&receipts)
            || elapsed.abs_diff(receipts) > MAX_SAMPLE_DRIFT_SECONDS
        {
            return None;
        }

        // A reset in any comparable counter can reveal a restart even if
        // wire traffic and the aggregate refusal counter already caught up.
        if next.build != self.build || next.load.forwarded_bytes < self.load.forwarded_bytes {
            return None;
        }
        Some(LoadInterval {
            seconds: NonZeroU64::new(elapsed)?,
            egress_bytes: next.load.wire_bytes.checked_sub(self.load.wire_bytes)?,
            admission_refusals: next
                .load
                .admission_refusals
                .checked_sub(self.load.admission_refusals)?,
            connection_refusals: match self
                .load
                .connections
                .as_deref()
                .zip(next.load.connections.as_deref())
            {
                Some((previous, current)) => Some(ConnectionRefusals::between(previous, current)?),
                None => None,
            },
        })
    }
}
