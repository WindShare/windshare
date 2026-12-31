mod activity;
mod api;
mod capacity;
mod checkpoint;
mod fleet;
mod flush;
mod heartbeat;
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

#[derive(Clone, serde::Deserialize, serde::Serialize)]
struct Member {
    key: [u8; 32],
    alias: String,
    enabled_version: u64,
}

type Members = BTreeMap<String, Member>;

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
    schedule: checkpoint::Schedule,
    cursor: heartbeat::Cursor,
    pending: BTreeMap<u64, Minute>,
    members: Option<Rc<Members>>,
    pruned_hour: Option<u64>,
}

impl History {
    pub fn members_changed(&mut self, store: &impl Store, now: u64) {
        self.members = None;
        let start = now / MINUTE * MINUTE;
        // A disabled relay owes no heartbeat for the partial minute. Older
        // deferred batches must keep their own membership on every retry.
        if self.pending.contains_key(&start) {
            let current = self.members(store);
            if let Some(open) = self.pending.get_mut(&start) {
                self.schedule.expedite();
                Rc::make_mut(&mut open.members).retain(|id, member| {
                    current
                        .get(id)
                        .is_some_and(|next| next.enabled_version == member.enabled_version)
                });
            }
        }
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
                            current.insert(
                                node.spec.node_key,
                                Member {
                                    key: node.key,
                                    alias: node.spec.alias,
                                    enabled_version: node.enabled_version,
                                },
                            );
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
    pub fn record(&mut self, store: &impl Store, now: u64, outcome: Outcome) {
        let at = match outcome {
            Outcome::RelayStatus(receipt) => receipt.identity().1,
            _ => now,
        };
        let start = at / MINUTE * MINUTE;
        // Before the first flush, the first open minute bounds recovery. A late
        // receipt must not reopen a slot already committed by the last instance.
        let boundary = if self.cursor.end == 0 {
            self.pending.keys().next().copied().unwrap_or(start)
        } else {
            self.cursor.end
        };
        if start < boundary {
            tracing::warn!(event = "monitor_late_receipt_discarded", start, now);
            return;
        }
        if let Some(minute) = self.pending.get_mut(&start) {
            let change = minute.record(at, outcome);
            self.schedule.observe(change);
            return;
        }
        // A change after this minute opened must not retroactively change
        // which relays were expected when a deferred write is retried.
        let minute = Minute::open(self.members(store), at, outcome);
        self.pending.insert(start, minute);
        self.schedule.expedite();
        if self.pending.len() > MAX_PENDING
            && let Some((lost, dropped)) = self.pending.pop_first()
        {
            self.cursor = heartbeat::Cursor::closing(lost);
            // Carry the count until the first surviving batch is committed.
            // Silent minutes and restarts alone are never proof of a dropped batch.
            if let Some(mut next) = self.pending.first_entry() {
                next.get_mut().dropped_batches += 1 + dropped.dropped_batches;
            }
            tracing::warn!(
                event = "monitor_minute_dropped",
                start = lost,
                limit = MAX_PENDING
            );
        }
    }
}
