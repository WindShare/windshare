use super::{
    FleetMinute, Outcome, Range, RelayWindow,
    api::{ApiRollup, Breakdown},
    capacity::{Capacity, Peak, Resolution},
    collection::Collection,
    refusals::RefusalTotals,
    reporting::Receipts,
    roster::Roster,
};
use crate::RelaySample;
use serde::{Deserialize, Serialize};
use std::collections::BTreeMap;

const BITS_PER_MEGABIT: u64 = 1_000_000;
const HIGH_LOAD_BPS_PER_MBPS: u64 = BITS_PER_MEGABIT * 80 / 100;

#[derive(Default, Serialize, Deserialize)]
pub(super) struct Totals {
    pub api: ApiRollup,
    #[serde(default, skip_serializing_if = "Capacity::is_empty")]
    pub capacity: Capacity,
    pub reporting_minutes: u64,
    #[serde(default, skip_serializing_if = "Collection::is_empty")]
    pub collection: Collection,
    // Earlier receipts mixed verified gaps with gaps of unknown origin.
    #[serde(
        default,
        rename = "verified_receipts",
        skip_serializing_if = "Receipts::is_empty"
    )]
    pub receipts: Receipts,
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

pub(super) struct RelayMinute {
    pub first: u64,
    pub last: u64,
    load: Option<Load>,
}

#[derive(Default)]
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

#[derive(Default)]
pub struct Minute {
    pub(super) api: Breakdown,
    pub(super) relays: BTreeMap<[u8; 32], RelayMinute>,
}

impl Minute {
    pub fn record(&mut self, outcome: Outcome) {
        self.api.record(outcome);
        if let Outcome::RelayStatus(receipt) = outcome {
            let (node, at) = receipt.identity();
            let relay = self.relays.entry(node).or_insert(RelayMinute {
                first: at,
                last: at,
                load: None,
            });
            // A delayed pair can land in one minute. The first receipt ends
            // prior silence and the last starts the next freshness window.
            relay.first = relay.first.min(at);
            relay.last = relay.last.max(at);
            if let Some(sample) = receipt.sample() {
                relay.load.get_or_insert_default().record(sample);
            }
        }
    }

    pub(super) fn project(
        &self,
        range: Range,
        scope: Option<&[u8; 32]>,
        at: u64,
        closed: Option<&Roster>,
        into: &mut Totals,
    ) {
        if let Some(node) = scope {
            if let Some(relay) = self.relays.get(node) {
                if let Some(load) = &relay.load {
                    into.add_node(load);
                }
                if closed.is_some_and(|roster| roster.expected(node, at)) {
                    into.receipts.observe(at, relay.sampled());
                }
            }
        } else {
            into.add_fleet(self, range);
            if let Some(roster) = closed.filter(|_| !self.relays.is_empty()) {
                into.receipts.fleet(at, roster, self);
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

    fn add_fleet(&mut self, minute: &Minute, range: Range) {
        self.api.add(&minute.api);
        let loads = minute
            .relays
            .iter()
            .filter_map(|(key, relay)| Some((key, relay.load.as_ref()?)));
        let mut fleet = FleetMinute::default();
        for (key, relay) in loads.clone() {
            fleet.add_relay(relay.window);
            self.add_pools(relay);
            if matches!(range, Range::Hours)
                && let Some(peak) = relay.utilization
            {
                self.capacity.observe(key, peak, relay.traffic.as_ref());
            }
        }
        if fleet.reporting_relays == 0 {
            return;
        }
        self.add_gauges(fleet.active_sessions, fleet.resident_shares);
        if let Some(rates) = fleet.intervals {
            let traffic = self.traffic.get_or_insert_default();
            traffic.observe(rates.egress_bps, None);
            traffic.minute_bps_sum = traffic
                .minute_bps_sum
                .saturating_add(u128::from(rates.egress_bps));
            traffic.sampled_minutes = traffic.sampled_minutes.saturating_add(1);
            for (_, relay) in loads {
                if let Some(volume) = &relay.traffic {
                    traffic.add_volume(volume);
                }
            }
        }
    }
}
