use super::{
    MINUTE, Minute, Roster,
    runs::{Interval, Runs},
};
use crate::nodes::REPORT_STALE_SECONDS;
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use serde::{Deserialize, Serialize};
use std::{borrow::Cow, collections::BTreeMap};

// A fresh collector must earn its own baseline. No heartbeat from an older
// instance or from before a lost batch can establish silence.
#[derive(Clone)]
pub(super) struct Clock {
    pub since: u64,
    latest: BTreeMap<[u8; 32], u64>,
}

impl Clock {
    pub fn new(since: u64) -> Self {
        Self {
            since,
            latest: BTreeMap::new(),
        }
    }

    pub fn advance(&mut self, at: u64, minute: &Minute) {
        self.latest
            .retain(|_, last| (at + MINUTE).saturating_sub(*last) < REPORT_STALE_SECONDS);
        self.latest
            .extend(minute.relays.iter().map(|(key, relay)| (*key, relay.last)));
    }

    // Only a heartbeat can change freshness inside a continuous span. Replay
    // earlier uncommitted receipts for timing when a UTC boundary splits it.
    pub fn project<'a>(
        &self,
        window: Interval,
        pending: impl Iterator<Item = (&'a u64, &'a Minute)>,
        roster: &Roster,
        into: &mut Timeouts,
    ) {
        let mut clock = Cow::Borrowed(self);
        let mut cursor = window.start;
        for (&at, minute) in pending.filter(|(_, minute)| !minute.relays.is_empty()) {
            let end = at + MINUTE;
            if cursor < end {
                clock.measure(cursor, end, Some(minute), roster, into);
                cursor = end;
            }
            // The common single-batch flush never clones the committed map.
            if end < window.end {
                clock.to_mut().advance(at, minute);
            }
        }
        if cursor < window.end {
            clock.measure(cursor, window.end, None, roster, into);
        }
    }

    fn measure(
        &self,
        from: u64,
        until: u64,
        receipt: Option<&Minute>,
        roster: &Roster,
        into: &mut Timeouts,
    ) {
        if until - self.since <= REPORT_STALE_SECONDS {
            return;
        }
        let mut intervals = Vec::new();
        // Enrollment may start and end inside an otherwise empty interval.
        // Clip only the output to the bucket, never the freshness baseline.
        for (id, _, enrolled, retired) in roster.during(None, self.since, until) {
            if retired <= from {
                continue;
            }
            let baseline = self
                .latest
                .get(id)
                .copied()
                .unwrap_or(self.since)
                .max(enrolled);
            let start = from.max(baseline + REPORT_STALE_SECONDS);
            if start >= retired {
                continue;
            }
            let end = receipt
                .and_then(|minute| minute.relays.get(id))
                .map_or(retired, |relay| retired.min(relay.first));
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
        // part of this interval. A short recovery can split the union.
        intervals.sort_unstable_by_key(|run| run.start);
        let mut cursor = from;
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
