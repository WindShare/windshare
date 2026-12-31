use super::{
    FleetMinute, Members, Outcome, RelayWindow,
    activity::Operations,
    api::Breakdown,
    capacity::{Peak, Resolution},
    checkpoint::Change,
    refusals::RefusalTotals,
};
use crate::RelaySample;
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use serde::{Deserialize, Serialize};
use std::{collections::BTreeMap, rc::Rc};

const BITS_PER_MEGABIT: u64 = 1_000_000;
const HIGH_LOAD_BPS_PER_MBPS: u64 = BITS_PER_MEGABIT * 80 / 100;

#[derive(Default, Serialize, Deserialize)]
pub(super) struct Totals {
    pub reporting_minutes: u64,
    pub peak_active_sessions: u64,
    pub peak_resident_shares: u64,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub peak_5s: Option<NodePeak>,
    pub full_pool_samples: Option<u64>,
    pub traffic: Option<Traffic>,
}

#[derive(Clone, Copy, Debug, Eq, PartialEq, Serialize, Deserialize)]
pub struct NodePeak {
    pub bps: u64,
    pub capacity_mbps: u32,
}

impl NodePeak {
    fn record(self, peak: &mut Option<Self>) {
        if peak.is_none_or(|previous| self.bps > previous.bps) {
            *peak = Some(self);
        }
    }
}

#[derive(Default, Serialize, Deserialize)]
pub(super) struct Traffic {
    pub egress_bytes: u128,
    pub sampled_seconds: u64,
    pub high_load_seconds: u64,
    pub admission_refusals: u64,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub connection_refusals: Option<RefusalTotals>,
    pub peak_egress_bps: u64,
    pub peak_capacity_mbps: Option<u32>,
    // Fleet rates have one observation per sampled minute regardless of
    // its relay count. Node rates instead weight the actual interval lengths.
    minute_bps_sum: u128,
    sampled_minutes: u64,
}

impl Traffic {
    pub fn average_bps(&self) -> u64 {
        let (bits, seconds) = if self.sampled_minutes == 0 {
            (
                self.egress_bytes.saturating_mul(u128::from(u8::BITS)),
                self.sampled_seconds,
            )
        } else {
            (self.minute_bps_sum, self.sampled_minutes)
        };
        u64::try_from(bits.div_ceil(u128::from(seconds.max(1)))).unwrap_or(u64::MAX)
    }

    fn observe(&mut self, bps: u64, capacity: Option<u32>) {
        if bps > self.peak_egress_bps || self.sampled_seconds == 0 {
            self.peak_egress_bps = bps;
            self.peak_capacity_mbps = capacity;
        }
    }

    fn add_volume(&mut self, other: &Self) {
        self.egress_bytes = self.egress_bytes.saturating_add(other.egress_bytes);
        self.sampled_seconds = self.sampled_seconds.saturating_add(other.sampled_seconds);
        self.high_load_seconds = self
            .high_load_seconds
            .saturating_add(other.high_load_seconds);
        self.admission_refusals = self
            .admission_refusals
            .saturating_add(other.admission_refusals);
        if let Some(counts) = &other.connection_refusals {
            self.connection_refusals.get_or_insert_default().add(counts);
        }
    }
}

#[derive(Serialize, Deserialize)]
pub(super) struct RelayMinute {
    pub first: u64,
    pub previous_reported_at: Option<u64>,
    pub last: u64,
    load: Option<Load>,
}

#[derive(Default, Serialize, Deserialize)]
struct Load {
    window: RelayWindow,
    utilization: Option<Peak>,
    peak_active_sessions: u64,
    peak_resident_shares: u64,
    peak_5s: Option<NodePeak>,
    full_pool_samples: Option<u64>,
    traffic: Option<Traffic>,
}

impl Load {
    fn record(&mut self, sample: RelaySample) {
        self.window.append(sample.into());
        // Node peaks can occur at different times, even within a minute.
        // Never sum them as inputs to a fleet peak.
        self.peak_active_sessions = self.peak_active_sessions.max(sample.active_sessions);
        self.peak_resident_shares = self.peak_resident_shares.max(sample.resident_shares);
        // The relay can measure a burst even on an early heartbeat for
        // which the authority cannot establish an interval delta.
        if let Some(bps) = sample.peak_5s_egress_bps {
            NodePeak {
                bps,
                capacity_mbps: sample.capacity_mbps,
            }
            .record(&mut self.peak_5s);
            Peak::observe(&mut self.utilization, bps, &sample, Resolution::FiveSeconds);
        }
        if let Some(full) = sample.pool_full {
            *self.full_pool_samples.get_or_insert(0) += u64::from(full);
        }
        let (Some(interval), Some(rates)) = (sample.interval, self.window.intervals) else {
            return;
        };
        let traffic = self.traffic.get_or_insert_default();
        let bps = rates.latest_egress_bps;
        Peak::observe(&mut self.utilization, bps, &sample, Resolution::Heartbeat);
        let seconds = interval.seconds.get();
        traffic.observe(bps, Some(sample.capacity_mbps));
        traffic.sampled_seconds += seconds;
        traffic.egress_bytes += u128::from(interval.egress_bytes);
        traffic.admission_refusals = rates.admission_refusals;
        // The window already sums admissions. Listener counters are independent
        // deltas, so take each once even on multiple receipts in this minute.
        if let Some(counts) = interval.connection_refusals {
            traffic
                .connection_refusals
                .get_or_insert_default()
                .add(&RefusalTotals::interval(counts, seconds));
        }
        if bps > u64::from(sample.capacity_mbps) * HIGH_LOAD_BPS_PER_MBPS {
            traffic.high_load_seconds += seconds;
        }
    }
}

impl RelayMinute {
    pub(super) fn sampled(&self) -> bool {
        self.load
            .as_ref()
            .is_some_and(|load| load.traffic.is_some())
    }
}

#[derive(Serialize, Deserialize)]
pub struct Minute {
    pub(super) members: Rc<Members>,
    pub(super) first_at: u64,
    pub(super) dropped_batches: u64,
    pub(super) api: Breakdown,
    pub(super) operations: Operations,
    pub(super) relays: BTreeMap<String, RelayMinute>,
}

impl Minute {
    pub fn open(members: Rc<Members>, at: u64, outcome: Outcome) -> Self {
        let mut minute = Self {
            members,
            first_at: at,
            dropped_batches: 0,
            api: Breakdown::default(),
            operations: Operations::default(),
            relays: BTreeMap::new(),
        };
        minute.record(at, outcome);
        minute
    }

    pub(super) fn record(&mut self, at: u64, outcome: Outcome) -> Change {
        self.first_at = self.first_at.min(at);
        self.api.record(outcome);
        self.operations.record(at, outcome);
        if let Outcome::RelayStatus(receipt) = outcome {
            let (node, at) = receipt.identity();
            let entry = self.relays.entry(URL_SAFE_NO_PAD.encode(node));
            // The latest node-load row can replay a first receipt. A second
            // receipt replaces that row, so its aggregate needs a checkpoint.
            let repeated = matches!(entry, std::collections::btree_map::Entry::Occupied(_));
            let relay = entry.or_insert_with(|| RelayMinute {
                first: at,
                previous_reported_at: receipt.previous_reported_at(),
                last: at,
                load: None,
            });
            // A delayed pair can land in one minute. The first receipt ends
            // prior silence and the last starts the next freshness window.
            if at < relay.first {
                relay.first = at;
                relay.previous_reported_at = receipt.previous_reported_at();
            }
            relay.last = relay.last.max(at);
            if let Some(sample) = receipt.sample() {
                relay.load.get_or_insert_default().record(sample);
            }
            if !repeated {
                return Change::Replayable;
            }
        }
        Change::NeedsSnapshot
    }

    pub(super) fn fleet(&self) -> Option<FleetMinute> {
        let mut fleet = FleetMinute::default();
        for load in self.relays.values().filter_map(|relay| relay.load.as_ref()) {
            fleet.add_relay(load.window);
        }
        (fleet.reporting_relays > 0).then_some(fleet)
    }
}

impl RelayMinute {
    pub(super) fn project(&self, totals: &mut Totals, peak: &mut Option<Peak>) {
        if let Some(load) = &self.load {
            totals.add_node(load);
            if let Some(candidate) = load.utilization {
                candidate.merge(peak);
            }
        }
    }
}

impl Totals {
    fn add_gauges(&mut self, sessions: u64, shares: u64) {
        self.reporting_minutes = self.reporting_minutes.saturating_add(1);
        self.peak_active_sessions = self.peak_active_sessions.max(sessions);
        self.peak_resident_shares = self.peak_resident_shares.max(shares);
    }

    fn add_pools(&mut self, other: &Load) {
        if let Some(full) = other.full_pool_samples {
            let total = self.full_pool_samples.get_or_insert(0);
            *total = total.saturating_add(full);
        }
    }

    fn add_node(&mut self, other: &Load) {
        if let Some(peak) = other.peak_5s {
            peak.record(&mut self.peak_5s);
        }
        self.add_gauges(other.peak_active_sessions, other.peak_resident_shares);
        self.add_pools(other);
        if let Some(volume) = &other.traffic {
            let traffic = self.traffic.get_or_insert_default();
            traffic.observe(volume.peak_egress_bps, volume.peak_capacity_mbps);
            traffic.add_volume(volume);
        }
    }

    pub(super) fn add_fleet(&mut self, minute: &Minute) {
        let Some(fleet) = minute.fleet() else { return };
        let loads = minute
            .relays
            .values()
            .filter_map(|relay| relay.load.as_ref());
        for load in loads.clone() {
            self.add_pools(load);
        }
        self.add_gauges(fleet.active_sessions, fleet.resident_shares);
        if let Some(rates) = fleet.intervals {
            let traffic = self.traffic.get_or_insert_default();
            traffic.observe(rates.egress_bps, None);
            traffic.minute_bps_sum = traffic
                .minute_bps_sum
                .saturating_add(u128::from(rates.egress_bps));
            traffic.sampled_minutes = traffic.sampled_minutes.saturating_add(1);
            for relay in loads {
                if let Some(volume) = &relay.traffic {
                    traffic.add_volume(volume);
                }
            }
        }
    }
}
