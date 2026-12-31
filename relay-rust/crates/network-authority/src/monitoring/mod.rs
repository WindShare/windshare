mod activity;
mod api;
mod capacity;
mod fleet;
mod flush;
mod operation;
mod refusals;
mod report;
mod rollup;

use crate::{Node, Store, fleet::topology::MAX_NODES};
pub use fleet::{FleetMinute, RelayWindow};
pub use operation::{Operation, Outcome};
use rollup::Minute;
pub use rollup::NodePeak;
use std::{collections::BTreeMap, rc::Rc};
use windshare_relay_access::entitlement::DAY_SECONDS;

pub const MINUTE: u64 = 60;
const HOUR: u64 = 60 * MINUTE;
// Bound retries and synchronous catch-up work even if SQLite remains unavailable.
const MAX_PENDING: usize = 6;
type Members = BTreeMap<String, String>;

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

    fn start(self, now: u64) -> u64 {
        let width = self.layout().1;
        now / width * width
    }

    fn first(self, now: u64) -> u64 {
        let (_, width, count) = self.layout();
        self.start(now).saturating_sub((count - 1) * width)
    }

    fn key(self, at: u64) -> String {
        format!("{}{:020}", self.layout().0, self.start(at))
    }
}

#[derive(Default)]
pub struct History {
    sealed_until: u64,
    pending: BTreeMap<u64, Minute>,
    members: Option<Rc<Members>>,
    pruned_hour: Option<u64>,
}

impl History {
    pub fn invalidate_members(&mut self) {
        self.members = None;
    }

    // Resolve membership lazily after management commits. Its failure cannot
    // roll back a directory change or prevent recording the rest of the minute.
    fn members(&mut self, store: &impl Store) -> Rc<Members> {
        if let Some(members) = self.members.as_ref() {
            return Rc::clone(members);
        }
        let mut current = Members::new();
        match store.scan("node/", Some(MAX_NODES)) {
            Ok(rows) => {
                for (id, raw) in rows {
                    match serde_json::from_str::<Node>(&raw) {
                        Ok(node) if node.reporting_capacity().is_some() => {
                            current.insert(node.spec.node_key, node.spec.alias);
                        }
                        Ok(_) => {}
                        Err(error) => tracing::warn!(event="monitor_member_invalid",id,%error),
                    }
                }
            }
            Err(error) => tracing::warn!(event="monitor_members_unavailable",%error),
        }
        let members = Rc::new(current);
        if !members.is_empty() {
            self.members = Some(Rc::clone(&members));
        }
        members
    }

    // Attribute a whole delta to its receipt minute, even across UTC midnight.
    pub fn record(&mut self, store: &impl Store, now: u64, outcome: Outcome) -> Option<u64> {
        let at = match outcome {
            Outcome::RelayStatus(receipt) => receipt.identity().1,
            _ => now,
        };
        let start = at / MINUTE * MINUTE;
        if start < self.sealed_until {
            tracing::warn!(event = "monitor_late_receipt_discarded", start, now);
            return None;
        }
        if let Some(minute) = self.pending.get_mut(&start) {
            minute.record(at, outcome);
            return None;
        }
        // A change after this minute opened must not retroactively change
        // which relays were expected when a deferred write is retried.
        let mut minute = Minute {
            members: self.members(store),
            ..Minute::default()
        };
        minute.record(at, outcome);
        self.pending.insert(start, minute);
        if self.pending.len() > MAX_PENDING
            && let Some((lost, _)) = self.pending.pop_first()
        {
            self.sealed_until = lost + MINUTE;
            tracing::warn!(
                event = "monitor_minute_dropped",
                start = lost,
                limit = MAX_PENDING
            );
        }
        Some(start)
    }
}
