mod activity;
mod api;
mod collection;
mod fleet;
mod flush;
mod refusals;
mod report;
mod reporting;
mod rollup;
pub mod roster;
mod runs;
mod timeouts;

use crate::{Store, store::key};
pub use activity::Activity;
use anyhow::Result;
pub use api::{Outcome, Service};
pub use fleet::{FleetMinute, RelayWindow};
pub use rollup::NodePeak;
use rollup::{Minute, Totals};
use roster::Roster;
use std::{
    cell::RefCell,
    collections::{BTreeMap, BTreeSet},
    rc::Rc,
};
use windshare_relay_access::entitlement::DAY_SECONDS;

pub const MINUTE: u64 = 60;
const HOUR: u64 = 60 * MINUTE;
const FLEET: &str = "fleet";
// Bound both heap use and the work in a synchronous catch-up transaction.
const MAX_DEFERRED_MINUTES: usize = 5;
const MAX_PENDING: usize = MAX_DEFERRED_MINUTES + 1;
const MAX_LOSS_MARKERS: usize = 24 * 60;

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
    first_full_minute: u64,
    clock: timeouts::Clock,
    pending: BTreeMap<u64, Minute>,
    lost: BTreeSet<u64>,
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
        Totals {
            receipts: reporting::Receipts::discarded(),
            ..Totals::default()
        }
    })
}

impl History {
    pub fn new(started_at: u64) -> Self {
        Self {
            first_full_minute: started_at.div_ceil(MINUTE) * MINUTE,
            ..Self::default()
        }
    }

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
            Outcome::RelayStatus(receipt) => receipt.identity().1,
            _ => now,
        };
        let start = at / MINUTE * MINUTE;
        if let Some(minute) = self.pending.get_mut(&start) {
            minute.record(outcome);
            return None;
        }
        // A late receipt cannot reconstruct an evicted batch.
        if self.lost.contains(&start) {
            tracing::warn!(event = "monitor_late_receipt_discarded", start, now);
            return None;
        }
        let mut minute = Minute::default();
        minute.record(outcome);
        self.pending.insert(start, minute);
        if self.pending.len() > MAX_PENDING
            && let Some((lost, _)) = self.pending.pop_first()
        {
            self.lost.insert(lost);
            tracing::warn!(
                event = "monitor_minute_dropped",
                start = lost,
                limit = MAX_PENDING
            );
            // A forgotten marker degrades to unknown, never a node incident.
            if self.lost.len() > MAX_LOSS_MARKERS {
                let expired = self.lost.pop_first();
                tracing::warn!(event = "monitor_loss_marker_expired", start = ?expired);
            }
        }
        Some(start)
    }
}
