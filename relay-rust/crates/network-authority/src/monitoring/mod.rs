mod activity;
mod api;
mod fleet;
mod refusals;
mod report;
mod rollup;

use crate::{
    Node, Store,
    fleet::topology::MAX_NODES,
    store::{key, save},
};
pub use activity::Activity;
use anyhow::Result;
pub use api::{Outcome, Service};
pub use fleet::{FleetMinute, RelayWindow};
#[cfg(test)]
pub use report::Coverage;
pub use rollup::NodePeak;
use rollup::{Minute, Totals};
use std::{cell::Cell, collections::BTreeMap};
use windshare_relay_access::entitlement::DAY_SECONDS;

pub const MINUTE: u64 = 60;
const HOUR: u64 = 60 * MINUTE;
const FLEET: &str = "fleet";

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

fn bucket_key(prefix: &str, start: u64) -> String {
    format!("{prefix}{start:020}")
}

fn record_key(prefix: &str, start: u64, node: Option<&[u8; 32]>) -> String {
    let bucket = bucket_key(prefix, start);
    node.map_or_else(|| format!("{bucket}/{FLEET}"), |id| key(&bucket, id))
}

fn read_totals(store: &impl Store, id: &str) -> Result<Totals> {
    Ok(store
        .get(id)?
        .map_or_else(Totals::default, |raw| decode_totals(id, &raw)))
}

fn decode_totals(id: &str, raw: &str) -> Totals {
    // One damaged projection must not strand an entire minute of healthy
    // relays. Real SQLite failures still roll back the batch for retry.
    serde_json::from_str(raw).unwrap_or_else(|error| {
        tracing::warn!(event = "monitor_period_discarded", id, %error);
        Totals::default()
    })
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
                store.delete_range(prefix, &bucket_key(prefix, range.first(start)))?;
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
}
