use super::{IntervalReport, Node, RelayReceipt, sampling::Observation};
use crate::{
    Authority, Environment, Store,
    store::{key, load, save},
};
use anyhow::Result;
use serde::{Deserialize, Serialize, de::IgnoredAny};
use windshare_relay_access::{
    build::NodeBuild,
    trust::CLOCK_SKEW,
    usage::{Admission, Load, REPORT_INTERVAL_SECONDS},
};

pub const REPORT_STALE_SECONDS: u64 = 3 * REPORT_INTERVAL_SECONDS;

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
    pub interval: Option<IntervalReport>,
}

#[derive(Serialize)]
struct LoadRow<'a> {
    #[serde(flatten)]
    heartbeat: &'a NodeHeartbeat,
    #[serde(skip_serializing_if = "Option::is_none")]
    interval: Option<IntervalReport>,
    // Normally the heartbeat itself is the sampling cursor. Only a rejected
    // observation needs a separate boundary to survive object eviction.
    #[serde(skip_serializing_if = "Option::is_none")]
    sampled_through: Option<u64>,
    // An idle collector may wake between any two nodes. Preserve its input
    // with the existing heartbeat write, without exposing it in NodeLoadReport.
    #[serde(skip_serializing_if = "Option::is_none")]
    receipt: Option<RelayReceipt>,
}

// Serde's flatten decoder buffers the entire nested connection snapshot per
// node. Read the flat storage layout directly on the dashboard's bulk path.
#[derive(Deserialize)]
struct StoredReport<I> {
    created_at: u64,
    reported_at: u64,
    build: Option<NodeBuild>,
    load: Load,
    interval: Option<I>,
    sampled_through: Option<u64>,
}

impl<I> StoredReport<I> {
    fn into_heartbeat(self) -> NodeHeartbeat {
        NodeHeartbeat {
            created_at: self.created_at,
            reported_at: self.reported_at,
            build: self.build,
            load: self.load,
        }
    }
}

struct Baseline {
    heartbeat: NodeHeartbeat,
    sampled_through: Option<u64>,
}

impl Baseline {
    fn decode(node: &[u8; 32], raw: &str) -> Result<Self> {
        let heartbeat = match serde_json::from_str::<StoredReport<IgnoredAny>>(raw) {
            Ok(row) => {
                let sampled_through = row.sampled_through;
                let heartbeat = row.into_heartbeat();
                if sampled_through.is_none_or(|at| {
                    (heartbeat.created_at..=heartbeat.reported_at.saturating_add(CLOCK_SKEW))
                        .contains(&at)
                }) {
                    return Ok(Self {
                        heartbeat,
                        sampled_through,
                    });
                }
                heartbeat
            }
            Err(_) => serde_json::from_str::<NodeHeartbeat>(raw)?,
        };
        // A damaged monitoring cursor cannot block a signed status or a drain.
        // The skew check bounds every time the previous status could have covered.
        let upper_bound = heartbeat.reported_at.saturating_add(CLOCK_SKEW);
        tracing::warn!(event = "relay_sample_cursor_invalid", ?node, upper_bound);
        Ok(Self {
            heartbeat,
            sampled_through: Some(upper_bound),
        })
    }
}

impl From<StoredReport<IntervalReport>> for NodeLoadReport {
    fn from(row: StoredReport<IntervalReport>) -> Self {
        Self {
            interval: row.interval,
            heartbeat: row.into_heartbeat(),
        }
    }
}

impl NodeHeartbeat {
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
        let (heartbeat, reason) = match serde_json::from_str::<StoredReport<IntervalReport>>(raw) {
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
        relay_capacity_mbps: Option<u32>,
        peak_5s_egress_bps: Option<u64>,
        mut heartbeat: NodeHeartbeat,
    ) -> Result<Option<RelayReceipt>> {
        let load_key = key("node-load", &node);
        let baseline = self
            .store
            .get(&load_key)?
            .map(|raw| Baseline::decode(&node, &raw))
            .transpose()?;
        let previous = baseline.as_ref().map(|row| &row.heartbeat);
        let previous_build = previous.and_then(|entry| entry.build.as_ref());
        let observation = baseline
            .as_ref()
            .map_or(Observation::Accepted { interval: None }, |row| {
                heartbeat.observe(&row.heartbeat, row.sampled_through)
            });
        let (sampled_through, interval) = match observation {
            Observation::OutOfOrder { sampled_through } => {
                tracing::debug!(
                    event = "relay_sample_out_of_order",
                    ?node,
                    created_at = heartbeat.created_at,
                    reported_at = heartbeat.reported_at,
                    sampled_through
                );
                (Some(sampled_through), None)
            }
            Observation::Retry => (None, None),
            Observation::Accepted { interval } => (None, interval),
        };
        // Persist every status across Durable Object eviction. A backward clock
        // step must not hide drain progress or create a fictitious sample.
        if let Some(entry) = previous {
            heartbeat.reported_at = heartbeat.reported_at.max(entry.reported_at);
        }
        let receipt = observation.relay_receipt(
            node,
            relay_capacity_mbps,
            &heartbeat,
            previous.map(|r| r.reported_at),
            peak_5s_egress_bps,
        );
        let next = LoadRow {
            heartbeat: &heartbeat,
            interval: interval.map(IntervalReport::from),
            sampled_through,
            receipt,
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
            previous_created_at = previous.map(|r| r.created_at),
            previous_reported_at = previous.map(|r| r.reported_at),
            wire_bytes = next.heartbeat.load.wire_bytes,
            peak_5s_egress_bps = receipt.and_then(RelayReceipt::sample).and_then(|s| s.peak_5s_egress_bps),
            interval_seconds = next.interval.map(|s| s.seconds.get()),
            egress_bytes = interval.map(|s| s.egress_bytes),
            average_egress_bps = next.interval.map(|s| s.average_egress_bps),
            interval_refusals = next.interval.map(|s| s.admission_refusals),
            connection_refusals = ?next.interval.and_then(|s| s.connection_refusals),
            build = next.heartbeat.build.as_ref().map(ToString::to_string)
        );
        Ok(receipt)
    }
}
