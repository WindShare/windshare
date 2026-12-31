use super::{
    MINUTE, Minute, Roster,
    runs::{Interval, Runs},
};
use crate::nodes::REPORT_STALE_SECONDS;
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use serde::{Deserialize, Serialize};
use std::collections::BTreeMap;

// Only committed, consecutive batches can establish silence. Nothing to
// restore on DO startup: the new collector must earn its own baseline.
#[derive(Clone, Default)]
pub(super) struct Clock {
    since: u64,
    end: u64,
    latest: BTreeMap<[u8; 32], u64>,
}

impl Clock {
    pub fn advance(&mut self, at: u64, minute: &Minute) {
        if self.end != at {
            self.since = at;
            self.latest.clear();
        }
        self.end = at + MINUTE;
        self.latest
            .retain(|_, last| self.end.saturating_sub(*last) < REPORT_STALE_SECONDS);
        self.latest
            .extend(minute.relays.iter().map(|(key, relay)| (*key, relay.last)));
    }

    pub fn measure(&self, at: u64, minute: &Minute, roster: &Roster, into: &mut Timeouts) {
        if self.end != at || at + MINUTE - self.since <= REPORT_STALE_SECONDS {
            return;
        }
        let mut intervals = Vec::new();
        for (id, enrolled) in roster.active(at) {
            let baseline = self
                .latest
                .get(id)
                .copied()
                .unwrap_or(self.since)
                .max(enrolled);
            let start = at.max(baseline + REPORT_STALE_SECONDS);
            if start >= at + MINUTE {
                continue;
            }
            let end = minute
                .relays
                .get(id)
                .map_or(at + MINUTE, |relay| relay.first);
            if start < end {
                let timeout = Interval { start, end };
                intervals.push(timeout);
                let next = Runs::single(timeout);
                into.nodes
                    .entry(URL_SAFE_NO_PAD.encode(id))
                    .and_modify(|runs| *runs = runs.join(next))
                    .or_insert(next);
            }
        }
        // Count wall time once, even when several nodes overlap for only
        // part of this minute. A short recovery can split the union.
        intervals.sort_unstable_by_key(|run| run.start);
        let mut cursor = at;
        for run in intervals {
            into.seconds = into
                .seconds
                .saturating_add(run.end.saturating_sub(cursor.max(run.start)));
            cursor = cursor.max(run.end);
        }
    }
}

// The fleet row already accompanies every node query. Keep only affected
// relays here so silent members never require additional node writes.
#[derive(Default, Serialize, Deserialize)]
pub(super) struct Timeouts {
    pub seconds: u64,
    pub nodes: BTreeMap<String, Runs>,
}
