use super::Node;
use crate::{
    Authority, Environment, Store,
    store::{key, load, save},
};
use anyhow::Result;
use serde::{Deserialize, Serialize};
use windshare_relay_access::{
    build::NodeBuild,
    usage::{Admission, ConnectionLoad, Load, REPORT_INTERVAL_SECONDS},
};

pub(super) const REPORT_STALE_SECONDS: u64 = 3 * REPORT_INTERVAL_SECONDS;
// Early retries are poor samples with second-resolution clocks.
const MIN_SAMPLE_SECONDS: u64 = REPORT_INTERVAL_SECONDS / 2;
// Allow one native report timeout (8 s) plus rounding of the two timestamps.
const MAX_SAMPLE_DRIFT_SECONDS: u64 = 10;

// The previous interval is never input to a new sample or a drain decision.
// Deserializing just the heartbeat skips it in the same node-load row.
#[derive(Clone, Debug, PartialEq, Eq, Deserialize, Serialize)]
pub struct NodeHeartbeat {
    pub created_at: u64,
    pub reported_at: u64,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub build: Option<NodeBuild>,
    pub load: Load,
}

#[derive(Clone, Debug, PartialEq, Eq, Serialize)]
pub struct NodeLoadReport {
    #[serde(flatten)]
    pub heartbeat: NodeHeartbeat,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub interval: Option<LoadInterval>,
}

// Serde's flatten decoder buffers the entire nested connection snapshot per
// node. Read the flat storage layout directly on the dashboard's bulk path.
#[derive(Deserialize)]
struct StoredReport {
    created_at: u64,
    reported_at: u64,
    build: Option<NodeBuild>,
    load: Load,
    interval: Option<LoadInterval>,
}

impl From<StoredReport> for NodeLoadReport {
    fn from(row: StoredReport) -> Self {
        Self {
            heartbeat: NodeHeartbeat {
                created_at: row.created_at,
                reported_at: row.reported_at,
                build: row.build,
                load: row.load,
            },
            interval: row.interval,
        }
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

#[derive(Clone, Copy, Debug, PartialEq, Eq, Deserialize, Serialize)]
pub struct LoadInterval {
    pub seconds: u64,
    pub average_egress_bps: u64,
    pub admission_refusals: u64,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub connection_refusals: Option<ConnectionRefusals>,
}

impl LoadInterval {
    fn consistent_with(self, load: &Load) -> bool {
        // No interval delta can exceed the counters for the entire process.
        (MIN_SAMPLE_SECONDS..=REPORT_STALE_SECONDS).contains(&self.seconds)
            && self.admission_refusals <= load.admission_refusals
            && u128::from(self.average_egress_bps) <= average_bps(load.wire_bytes, self.seconds)
            && self.connection_refusals.is_none_or(|counts| {
                load.connections
                    .as_deref()
                    .is_some_and(|pools| counts.consistent_with(pools))
            })
    }
}

fn average_bps(bytes: u64, seconds: u64) -> u128 {
    // Keep zero exclusive to idle intervals, even below one bit per second.
    (u128::from(bytes) * u128::from(u8::BITS)).div_ceil(u128::from(seconds))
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
        let bytes = next.load.wire_bytes.checked_sub(self.load.wire_bytes)?;
        Some(LoadInterval {
            seconds: elapsed,
            average_egress_bps: u64::try_from(average_bps(bytes, elapsed)).ok()?,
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

    pub(super) fn permits_cutoff(&self, node: &Node, now: u64) -> bool {
        // Measure confirmation freshness on the authority receipt clock rather than
        // comparing the node's local wall clock against `now`.
        node.admission() != Admission::Accepting
            && node.version > 0
            && self.load.applied_policy_version == node.version
            && self.load.resident_shares == 0
            && now.saturating_sub(self.reported_at) <= 2 * REPORT_INTERVAL_SECONDS
    }
}

impl NodeLoadReport {
    pub(super) fn decode(node: &Node, raw: &str) -> Result<Self> {
        let (heartbeat, reason) = match serde_json::from_str::<StoredReport>(raw) {
            Ok(row) => {
                let report = Self::from(row);
                if report
                    .interval
                    .is_none_or(|i| i.consistent_with(&report.heartbeat.load))
                {
                    return Ok(report);
                }
                (report.heartbeat, "inconsistent_interval")
            }
            // Retry only damaged rows, against the strict heartbeat schema.
            // A storage error or unreadable heartbeat must still reach the caller.
            Err(_) => (
                serde_json::from_str::<NodeHeartbeat>(raw)?,
                "invalid_interval",
            ),
        };
        tracing::warn!(
            event = "node_load_interval_discarded",
            node_key = %node.spec.node_key,
            reported_at = heartbeat.reported_at,
            reason,
        );
        Ok(Self {
            heartbeat,
            interval: None,
        })
    }
}

impl<R: Store, E: Environment> Authority<R, E> {
    pub(crate) fn cutoff_ready(&self, node: &Node) -> Result<bool> {
        let heartbeat = load::<NodeHeartbeat>(&self.store, &key("node-load", &node.key))?;
        Ok(heartbeat.is_some_and(|h| h.permits_cutoff(node, self.environment.now())))
    }

    pub(crate) fn record_heartbeat(
        &mut self,
        node: [u8; 32],
        mut heartbeat: NodeHeartbeat,
    ) -> Result<NodeLoadReport> {
        let load_key = key("node-load", &node);
        let previous = load::<NodeHeartbeat>(&self.store, &load_key)?;
        let previous_build = previous.as_ref().and_then(|entry| entry.build.as_ref());
        // Persist every status across Durable Object eviction. A backward clock
        // step must not hide drain progress or create a fictitious sample.
        if let Some(entry) = &previous {
            heartbeat.reported_at = heartbeat.reported_at.max(entry.reported_at);
        }
        let interval = previous
            .as_ref()
            .and_then(|entry| entry.interval_until(&heartbeat));
        let next = NodeLoadReport {
            heartbeat,
            interval,
        };
        save(&mut self.store, &load_key, &next)?;
        if previous_build != next.heartbeat.build.as_ref() {
            tracing::info!(
                event = "node_build_changed",
                ?node,
                previous = previous_build.map(ToString::to_string),
                current = next.heartbeat.build.as_ref().map(ToString::to_string),
            );
        }
        tracing::debug!(
            event = "node_load_recorded",
            ?node,
            created_at = next.heartbeat.created_at,
            reported_at = next.heartbeat.reported_at,
            previous_created_at = previous.as_ref().map(|r| r.created_at),
            previous_reported_at = previous.as_ref().map(|r| r.reported_at),
            wire_bytes = next.heartbeat.load.wire_bytes,
            interval_seconds = next.interval.map(|s| s.seconds),
            average_egress_bps = next.interval.map(|s| s.average_egress_bps),
            interval_refusals = next.interval.map(|s| s.admission_refusals),
            connection_refusals = ?next.interval.and_then(|s| s.connection_refusals),
            build = next.heartbeat.build.as_ref().map(ToString::to_string)
        );
        Ok(next)
    }
}
