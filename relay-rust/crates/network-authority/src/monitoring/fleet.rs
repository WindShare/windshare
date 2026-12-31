use crate::RelaySample;
use serde::{Deserialize, Serialize};

// The caller defines the window (rolling or UTC). Keep only the fields that
// contribute to a fleet point, even when retaining one receipt per second.
#[derive(Clone, Copy, Default, Serialize, Deserialize)]
pub struct RelayWindow {
    pub active_sessions: u64,
    pub resident_shares: u64,
    pub intervals: Option<Intervals>,
}

#[derive(Clone, Copy, Serialize, Deserialize)]
pub struct Intervals {
    pub latest_egress_bps: u64,
    pub admission_refusals: u64,
}

impl From<RelaySample> for RelayWindow {
    fn from(sample: RelaySample) -> Self {
        Self {
            active_sessions: sample.active_sessions,
            resident_shares: sample.resident_shares,
            intervals: sample.interval.map(|i| Intervals {
                latest_egress_bps: i.average_egress_bps(),
                admission_refusals: i.admission_refusals,
            }),
        }
    }
}

impl RelayWindow {
    // A new heartbeat always replaces the gauges, even with zero. A missing
    // interval cannot invalidate an earlier rate or undo any refusal deltas.
    pub fn append(&mut self, newer: Self) {
        self.active_sessions = newer.active_sessions;
        self.resident_shares = newer.resident_shares;
        if let Some(mut next) = newer.intervals {
            if let Some(previous) = self.intervals {
                next.admission_refusals = next
                    .admission_refusals
                    .saturating_add(previous.admission_refusals);
            }
            self.intervals = Some(next);
        }
    }
}

#[derive(Clone, Copy, Debug, Default, PartialEq, Eq, Deserialize, Serialize)]
pub struct FleetMinute {
    pub reporting_relays: usize,
    pub active_sessions: u64,
    pub resident_shares: u64,
    pub intervals: Option<IntervalTotals>,
}

#[derive(Clone, Copy, Debug, Default, PartialEq, Eq, Deserialize, Serialize)]
pub struct IntervalTotals {
    pub sampled_relays: usize,
    pub egress_bps: u64,
    pub admission_refusals: u64,
}

impl FleetMinute {
    // Count each relay once. Shares on multiple relays consume resources on
    // each of them, so this is a count of resident records, not unique links.
    pub fn add_relay(&mut self, relay: RelayWindow) {
        self.reporting_relays += 1;
        self.active_sessions = self.active_sessions.saturating_add(relay.active_sessions);
        self.resident_shares = self.resident_shares.saturating_add(relay.resident_shares);
        if let Some(intervals) = relay.intervals {
            let total = self.intervals.get_or_insert_default();
            total.sampled_relays += 1;
            total.egress_bps = total.egress_bps.saturating_add(intervals.latest_egress_bps);
            total.admission_refusals = total
                .admission_refusals
                .saturating_add(intervals.admission_refusals);
        }
    }
}
