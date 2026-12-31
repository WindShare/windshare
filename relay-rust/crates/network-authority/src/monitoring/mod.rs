mod activity;
mod api;
mod fleet;
mod rollup;

use crate::{
    Node, Store,
    fleet::topology::MAX_NODES,
    store::{key, load, save},
};
pub use activity::Activity;
use anyhow::Result;
use api::ApiReport;
pub use api::{Outcome, Service};
pub use fleet::{FleetMinute, RelayWindow};
pub use rollup::NodePeak;
use rollup::{Minute, Totals, Traffic};
use serde::Serialize;
use std::{cell::Cell, collections::BTreeMap};
use windshare_relay_access::entitlement::DAY_SECONDS;

pub const MINUTE: u64 = 60;
const HOUR: u64 = 60 * MINUTE;

#[derive(Clone, Copy)]
pub enum Range {
    Hours,
    Days,
}

impl Range {
    fn layout(self) -> (&'static str, u64, u64) {
        match self {
            Self::Hours => ("monitor/h/", HOUR, 24),
            Self::Days => ("monitor/d/", DAY_SECONDS, 30),
        }
    }

    fn first(self, now: u64) -> u64 {
        let (_, width, count) = self.layout();
        (now / width).saturating_sub(count - 1) * width
    }
}

#[derive(Default)]
pub struct History {
    pending: BTreeMap<u64, Minute>,
    roster: Cell<Option<usize>>,
    pruned_hour: Option<u64>,
}

fn record_key(prefix: &str, start: u64, node: Option<&[u8; 32]>) -> String {
    let bucket = format!("{prefix}{start:020}");
    node.map_or_else(|| format!("{bucket}/fleet"), |id| key(&bucket, id))
}

fn read_totals(store: &impl Store, id: &str) -> Result<Totals> {
    match load(store, id) {
        Ok(row) => Ok(row.unwrap_or_default()),
        // One damaged projection must not strand an entire minute of healthy
        // relays. Real SQLite failures still roll back the batch for retry.
        Err(error) if error.is::<serde_json::Error>() => {
            tracing::warn!(event = "monitor_period_discarded", id, %error);
            Ok(Totals::default())
        }
        Err(error) => Err(error),
    }
}

impl History {
    pub fn invalidate_roster(&self) {
        self.roster.set(None);
    }

    fn expected(&self, store: &impl Store) -> Result<usize> {
        if let Some(count) = self.roster.get() {
            return Ok(count);
        }
        // Only enrollment and lifecycle transitions can change membership.
        // Never walk the roster for each heartbeat or a public API request.
        let mut count = 0;
        for (_, raw) in store.scan("node/", Some(MAX_NODES))? {
            let node: Node = serde_json::from_str(&raw)?;
            count += usize::from(node.reporting_capacity().is_some());
        }
        self.roster.set(Some(count));
        Ok(count)
    }

    // Attribute the entire delta to its receipt minute, even across UTC
    // midnight. The counters don't reveal when the bytes crossed the wire.
    pub fn record(&mut self, now: u64, outcome: Outcome) -> Option<u64> {
        let at = match outcome {
            Outcome::RelayStatus(sample) => sample.reported_at,
            _ => now,
        };
        let start = at / MINUTE * MINUTE;
        let schedule = !self.pending.contains_key(&start);
        self.pending.entry(start).or_default().record(outcome);
        schedule.then_some(start)
    }

    // Called in a dedicated transaction. Only discard the in-memory batch
    // after the host has confirmed commit, including transactionSync failures.
    pub fn persist(&self, store: &mut impl Store, start: u64) -> Result<()> {
        let Some(minute) = self.pending.get(&start) else {
            return Ok(());
        };
        let expected = if minute.relays.is_empty() {
            0
        } else {
            self.expected(store)?
        };
        for range in [Range::Hours, Range::Days] {
            let (prefix, width, _) = range.layout();
            let period = start / width * width;
            if self.pruned_hour != Some(start / HOUR) {
                // Time-first keys also expire removed nodes without an inventory.
                store.delete_range(prefix, &format!("{prefix}{:020}", range.first(start)))?;
            }
            for scope in std::iter::once(None).chain(minute.relays.keys().map(Some)) {
                let id = record_key(prefix, period, scope);
                let mut totals = read_totals(store, &id)?;
                minute.project(scope, expected, &mut totals);
                save(store, &id, &totals)?;
            }
        }
        Ok(())
    }

    pub fn finish(&mut self, start: u64, committed: bool) {
        if committed {
            self.pruned_hour = Some(start / HOUR);
        }
        self.pending.remove(&start);
    }

    // The overview needs just today's fleet row. Open minutes contribute
    // API counts without projecting relay load or resolving the roster.
    pub fn accounts_created_today(&self, store: &impl Store, now: u64) -> Result<Option<u64>> {
        let (prefix, width, _) = Range::Days.layout();
        let start = now / width * width;
        let mut api = read_totals(store, &record_key(prefix, start, None))?.api;
        for (_, minute) in self.pending.range(start..start + width) {
            api.add(&minute.api);
        }
        Ok(api.report().map(|report| report.accounts_created))
    }

    pub fn report(
        &self,
        store: &impl Store,
        now: u64,
        range: Range,
        node: Option<&[u8; 32]>,
    ) -> Result<Vec<Period>> {
        let (prefix, width, _) = range.layout();
        let mut rows = Vec::new();
        for start in (range.first(now)..=now).step_by(usize::try_from(width)?) {
            let id = record_key(prefix, start, node);
            let mut totals = read_totals(store, &id)?;
            // Include the open minute without forcing a write on a console read.
            for (_, minute) in self.pending.range(start..start + width) {
                let expected = if node.is_none() && !minute.relays.is_empty() {
                    self.expected(store)?
                } else {
                    0
                };
                minute.project(node, expected, &mut totals);
            }
            let elapsed = ((now - start) / MINUTE + 1).min(width / MINUTE);
            rows.push(Period::new(start, elapsed, totals));
        }
        Ok(rows)
    }
}

#[derive(Serialize)]
pub struct Period {
    pub start: u64,
    pub api: Option<ApiReport>,
    pub relay: Option<Relay>,
}

#[derive(Serialize)]
pub struct Relay {
    pub complete_minutes: u64,
    pub elapsed_minutes: u64,
    pub peak_active_sessions: u64,
    pub peak_resident_shares: u64,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub peak_5s: Option<NodePeak>,
    pub full_pool_samples: Option<u64>,
    pub traffic: Option<Bandwidth>,
}

#[derive(Serialize)]
pub struct Bandwidth {
    pub egress_bytes: String,
    pub average_egress_bps: u64,
    pub peak_egress_bps: u64,
    pub peak_capacity_mbps: Option<u32>,
    pub sampled_seconds: u64,
    pub high_load_seconds: u64,
    pub admission_refusals: u64,
}

impl Period {
    fn new(start: u64, elapsed_minutes: u64, totals: Totals) -> Self {
        Self {
            start,
            api: totals.api.report(),
            relay: (totals.reporting_minutes > 0).then(|| Relay {
                complete_minutes: totals.complete_minutes,
                elapsed_minutes,
                peak_active_sessions: totals.peak_active_sessions,
                peak_resident_shares: totals.peak_resident_shares,
                peak_5s: totals.peak_5s,
                full_pool_samples: totals.full_pool_samples,
                traffic: totals.traffic.map(Bandwidth::from),
            }),
        }
    }
}

impl From<Traffic> for Bandwidth {
    fn from(value: Traffic) -> Self {
        Self {
            egress_bytes: value.egress_bytes.to_string(),
            average_egress_bps: value.average_bps(),
            peak_egress_bps: value.peak_egress_bps,
            peak_capacity_mbps: value.peak_capacity_mbps,
            sampled_seconds: value.sampled_seconds,
            high_load_seconds: value.high_load_seconds,
            admission_refusals: value.admission_refusals,
        }
    }
}
