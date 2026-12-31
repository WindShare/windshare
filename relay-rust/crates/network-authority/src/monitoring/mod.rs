mod activity;
mod api;
mod fleet;
mod refusals;
mod report;
mod reporting;
mod rollup;
pub mod roster;

use crate::{
    Store,
    store::{key, save},
};
pub use activity::Activity;
use anyhow::Result;
pub use api::{Outcome, Service};
pub use fleet::{FleetMinute, RelayWindow};
pub use rollup::NodePeak;
use rollup::{Minute, Totals};
use roster::Roster;
use std::{cell::RefCell, collections::BTreeMap, rc::Rc};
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
    roster: RefCell<Option<Rc<Roster>>>,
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
        self.roster.take();
    }

    fn roster(&self, store: &impl Store) -> Result<Rc<Roster>> {
        if let Some(roster) = self.roster.borrow().as_ref() {
            return Ok(Rc::clone(roster));
        }
        // The first console view may import the directory after DO startup.
        let roster = Rc::new(Roster::read(store)?);
        if !roster.is_empty() {
            self.roster.replace(Some(Rc::clone(&roster)));
        }
        Ok(roster)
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
        let roster = (!minute.relays.is_empty())
            .then(|| self.roster(store))
            .transpose()?;
        if self.pruned_hour != Some(start / HOUR) {
            roster::prune(store, start)?;
        }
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
                minute.project(scope, start, roster.as_deref(), &mut totals);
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
}
