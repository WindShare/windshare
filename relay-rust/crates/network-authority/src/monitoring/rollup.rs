use super::{FleetMinute, RelayWindow};
use crate::RelaySample;
use serde::{Deserialize, Serialize};
use std::collections::BTreeMap;

const BITS_PER_MEGABIT: u64 = 1_000_000;
const HIGH_LOAD_BPS_PER_MBPS: u64 = BITS_PER_MEGABIT * 80 / 100;

#[derive(Clone, Copy)]
pub enum Outcome {
    AccountCreated,
    RelayStatus(RelaySample),
    Response(u16),
    HandlerError,
}

#[derive(Default, Copy, Clone, Serialize, Deserialize)]
pub struct Api {
    pub requests: u64,
    pub server_errors: u64,
    pub rate_limited: u64,
    pub accounts_created: u64,
}

impl Api {
    fn add(&mut self, other: Self) {
        self.requests = self.requests.saturating_add(other.requests);
        self.server_errors = self.server_errors.saturating_add(other.server_errors);
        self.rate_limited = self.rate_limited.saturating_add(other.rate_limited);
        self.accounts_created = self.accounts_created.saturating_add(other.accounts_created);
    }
}

#[derive(Default, Serialize, Deserialize)]
pub(super) struct Totals {
    pub api: Api,
    pub reporting_minutes: u64,
    pub complete_minutes: u64,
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
    }
}

#[derive(Default)]
pub(super) struct RelayMinute {
    window: RelayWindow,
    peak_active_sessions: u64,
    peak_resident_shares: u64,
    peak_5s: Option<NodePeak>,
    full_pool_samples: Option<u64>,
    traffic: Option<Traffic>,
}

impl RelayMinute {
    fn record(&mut self, sample: RelaySample) {
        self.window.append(sample.into());
        // Node peaks can occur at different times, even within a minute.
        // Keep them for node reports only, never as inputs to a fleet peak.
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
        }
        if let Some(full) = sample.pool_full {
            *self.full_pool_samples.get_or_insert(0) += u64::from(full);
        }
        let (Some(interval), Some(rates)) = (sample.interval, self.window.intervals) else {
            return;
        };
        let traffic = self.traffic.get_or_insert_default();
        let bps = rates.latest_egress_bps;
        let seconds = interval.seconds.get();
        traffic.observe(bps, Some(sample.capacity_mbps));
        traffic.sampled_seconds += seconds;
        traffic.egress_bytes += u128::from(interval.egress_bytes);
        traffic.admission_refusals = rates.admission_refusals;
        if bps > u64::from(sample.capacity_mbps) * HIGH_LOAD_BPS_PER_MBPS {
            traffic.high_load_seconds += seconds;
        }
    }
}

#[derive(Default)]
pub struct Minute {
    api: Api,
    pub(super) relays: BTreeMap<[u8; 32], RelayMinute>,
}

impl Minute {
    pub fn record(&mut self, outcome: Outcome) {
        self.api.requests += 1;
        match outcome {
            Outcome::AccountCreated => self.api.accounts_created += 1,
            Outcome::RelayStatus(sample) => {
                self.relays.entry(sample.node).or_default().record(sample);
            }
            Outcome::Response(429) => self.api.rate_limited += 1,
            Outcome::Response(500..=599) | Outcome::HandlerError => self.api.server_errors += 1,
            Outcome::Response(_) => {}
        }
    }

    pub(super) fn project(&self, scope: Option<&[u8; 32]>, expected: usize, into: &mut Totals) {
        if let Some(node) = scope {
            if let Some(relay) = self.relays.get(node) {
                into.add_node(relay);
            }
        } else {
            into.add_fleet(self, expected);
        }
    }
}

impl Totals {
    fn add_gauges(&mut self, sessions: u64, shares: u64, complete: bool) {
        self.reporting_minutes = self.reporting_minutes.saturating_add(1);
        self.complete_minutes = self.complete_minutes.saturating_add(u64::from(complete));
        self.peak_active_sessions = self.peak_active_sessions.max(sessions);
        self.peak_resident_shares = self.peak_resident_shares.max(shares);
    }

    fn add_pools(&mut self, other: &RelayMinute) {
        if let Some(full) = other.full_pool_samples {
            let total = self.full_pool_samples.get_or_insert(0);
            *total = total.saturating_add(full);
        }
    }

    fn add_node(&mut self, other: &RelayMinute) {
        if let Some(peak) = other.peak_5s {
            peak.record(&mut self.peak_5s);
        }
        self.add_gauges(
            other.peak_active_sessions,
            other.peak_resident_shares,
            other.traffic.is_some(),
        );
        self.add_pools(other);
        if let Some(volume) = &other.traffic {
            let traffic = self.traffic.get_or_insert_default();
            traffic.observe(volume.peak_egress_bps, volume.peak_capacity_mbps);
            traffic.add_volume(volume);
        }
    }

    fn add_fleet(&mut self, minute: &Minute, expected: usize) {
        self.api.add(minute.api);
        if minute.relays.is_empty() {
            return;
        }
        let mut fleet = FleetMinute::default();
        for relay in minute.relays.values() {
            fleet.add_relay(relay.window);
            self.add_pools(relay);
        }
        let complete = fleet.reporting_relays == expected
            && fleet
                .intervals
                .is_some_and(|i| i.sampled_relays == expected);
        self.add_gauges(fleet.active_sessions, fleet.resident_shares, complete);
        if let Some(rates) = fleet.intervals {
            let traffic = self.traffic.get_or_insert_default();
            traffic.observe(rates.egress_bps, None);
            traffic.minute_bps_sum = traffic
                .minute_bps_sum
                .saturating_add(u128::from(rates.egress_bps));
            traffic.sampled_minutes = traffic.sampled_minutes.saturating_add(1);
            for relay in minute.relays.values() {
                if let Some(volume) = &relay.traffic {
                    traffic.add_volume(volume);
                }
            }
        }
    }
}
