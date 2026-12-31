use super::{MINUTE, Member, activity, rollup::RelayMinute};
use crate::{Store, nodes::REPORT_STALE_SECONDS, store::load};
use serde::{Deserialize, Serialize};
use std::{collections::BTreeMap, ops::Range};

#[derive(Serialize, Deserialize)]
struct Baseline {
    enabled_version: u64,
    since: u64,
}

#[derive(Default, Serialize, Deserialize)]
pub struct Cursor {
    pub(super) end: u64,
    latest: BTreeMap<String, Baseline>,
}

impl Cursor {
    // A sleeping collector can resume only from an adjacent committed minute.
    // Even a single missing slot could hide an uncommitted heartbeat.
    pub(super) fn resume(store: &impl Store, start: u64) -> Self {
        #[derive(Deserialize)]
        struct Checkpoint {
            cursor: Cursor,
        }
        let Some(last) = start.checked_sub(MINUTE) else {
            return Self::default();
        };
        match load::<Checkpoint>(store, &activity::key(last)) {
            Ok(Some(slot)) if slot.cursor.end == start => {
                tracing::debug!(
                    event = "monitor_heartbeat_resumed",
                    start,
                    nodes = slot.cursor.latest.len()
                );
                slot.cursor
            }
            Err(error) => {
                tracing::warn!(event="monitor_heartbeat_checkpoint_unavailable",start,%error);
                Self::default()
            }
            _ => Self::default(),
        }
    }

    pub(super) fn closing(start: u64) -> Self {
        Self {
            end: start + MINUTE,
            ..Self::default()
        }
    }

    pub(super) fn observe(
        &mut self,
        previous: &Self,
        id: &str,
        member: &Member,
        first_at: u64,
        receipt: Option<&RelayMinute>,
    ) -> Option<Range<u64>> {
        let enabled_version = member.enabled_version;
        let prior = previous
            .latest
            .get(id)
            .filter(|b| b.enabled_version == enabled_version);
        let since = prior.map_or(first_at, |b| b.since);
        self.latest.insert(
            id.to_owned(),
            Baseline {
                enabled_version,
                since: receipt.map_or(since, |beat| beat.last),
            },
        );
        // Without either a prior baseline or a heartbeat, this minute starts
        // a clock but cannot establish that the relay was fresh.
        if prior.is_none() && receipt.is_none() {
            return None;
        }
        let from = previous.end.max(since.saturating_add(REPORT_STALE_SECONDS));
        let until = receipt.map_or(self.end, |beat| beat.first);
        Some(from.min(until)..until)
    }
}
