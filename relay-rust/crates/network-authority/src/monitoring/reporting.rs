use super::{MINUTE, report::Window, rollup::Minute, roster::Roster};
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use serde::{Deserialize, Serialize};
use std::collections::BTreeSet;

// Absolute half-open UTC runs usually cost one pair per period. Keeping their
// positions lets an entirely silent minute be inferred without a timer, a
// synthetic zero, or a write for every missing node.
#[derive(Default, Serialize, Deserialize)]
#[serde(try_from = "Vec<(u64, u64)>")]
struct Minutes(Vec<(u64, u64)>);

impl TryFrom<Vec<(u64, u64)>> for Minutes {
    type Error = &'static str;

    fn try_from(runs: Vec<(u64, u64)>) -> Result<Self, Self::Error> {
        // The binary searches below require sorted, non-overlapping runs.
        let mut previous = 0;
        for &(from, to) in &runs {
            if from < previous
                || from >= to
                || !from.is_multiple_of(MINUTE)
                || !to.is_multiple_of(MINUTE)
            {
                return Err("invalid heartbeat minute range");
            }
            previous = to;
        }
        Ok(Self(runs))
    }
}

impl Minutes {
    fn include(&mut self, start: u64, end: u64) {
        let first = self.0.partition_point(|&(_, to)| to < start);
        let last = self.0.partition_point(|&(from, _)| from <= end);
        if first == last {
            self.0.insert(first, (start, end));
        } else {
            self.0[first] = (start.min(self.0[first].0), end.max(self.0[last - 1].1));
            self.0.drain(first + 1..last);
        }
    }

    fn len(&self) -> u64 {
        self.0
            .iter()
            .map(|&(start, end)| (end - start) / MINUTE)
            .sum()
    }

    fn covers(&self, start: u64, end: u64) -> bool {
        let first = self.0.partition_point(|&(_, to)| to <= start);
        self.0
            .get(first)
            .is_some_and(|&(from, to)| from <= start && end <= to)
    }

    fn gaps(&self, start: u64, end: u64, mut visit: impl FnMut(u64, u64)) {
        let mut cursor = start;
        for &(from, to) in &self.0 {
            if from >= end {
                break;
            }
            if from > cursor {
                visit(cursor, from);
            }
            cursor = cursor.max(to);
        }
        if cursor < end {
            visit(cursor, end);
        }
    }
}

#[derive(Default, Serialize, Deserialize)]
pub(super) struct Receipts {
    observed: Minutes,
    sampled: u64,
    #[serde(default)]
    partial: u64,
    #[serde(default, skip_serializing_if = "BTreeSet::is_empty")]
    missed: BTreeSet<String>,
}

impl Receipts {
    pub fn is_empty(&self) -> bool {
        self.observed.0.is_empty()
    }

    pub fn observe(&mut self, at: u64, sampled: bool) {
        self.observed.include(at, at + MINUTE);
        self.sampled = self.sampled.saturating_add(u64::from(sampled));
    }

    pub fn fleet(&mut self, at: u64, roster: &Roster, minute: &Minute) {
        let mut any = false;
        let mut complete = true;
        let mut sampled = true;
        for (id, _, _, _) in roster.during(None, at, at + MINUTE) {
            if let Some(relay) = minute.relays.get(id) {
                any = true;
                sampled &= relay.sampled();
            } else {
                complete = false;
                self.missed.insert(URL_SAFE_NO_PAD.encode(id));
            }
        }
        if any {
            self.observe(at, complete && sampled);
            self.partial = self.partial.saturating_add(u64::from(!complete));
        }
    }

    pub fn report(
        self,
        roster: &Roster,
        node: Option<&[u8; 32]>,
        window: Window,
    ) -> Option<Coverage> {
        let mut expected = Minutes::default();
        let mut longest: Option<Gap> = None;
        let mut alias = None;
        let mut missed = self.missed;
        let mut tracked = false;
        for (id, name, from, until) in roster.during(node, window.start, window.end()) {
            // Show an enabled relay as collecting until its first minute
            // closes. The open minute cannot create or fill a historical gap.
            tracked = true;
            let to = until.min(window.closed_end());
            if from < to {
                expected.include(from, to);
            }
            if node.is_some() {
                alias = Some(name.to_owned());
                self.observed.gaps(from, to, |start, end| {
                    if longest.is_none_or(|previous| end - start >= previous.end - previous.start) {
                        longest = Some(Gap { start, end });
                    }
                });
            } else if from < to && !self.observed.covers(from, to) {
                // Partial minutes already identify missing members. Intersect
                // entirely silent spans with each lifetime, not today's roster.
                missed.insert(URL_SAFE_NO_PAD.encode(id));
            }
        }
        let expected_minutes = expected.len();
        tracked.then(|| Coverage {
            expected_minutes,
            heartbeat_minutes: self.observed.len().saturating_sub(self.partial),
            sampled_minutes: self.sampled,
            detail: alias.map_or(
                Detail::Fleet {
                    affected_nodes: missed.len(),
                },
                |alias| Detail::Node {
                    alias,
                    longest_gap: longest,
                },
            ),
        })
    }
}

#[derive(Debug, Serialize, PartialEq, Eq)]
pub struct Coverage {
    pub expected_minutes: u64,
    pub heartbeat_minutes: u64,
    pub sampled_minutes: u64,
    #[serde(flatten)]
    pub detail: Detail,
}

#[derive(Debug, Serialize, PartialEq, Eq)]
#[serde(tag = "scope", rename_all = "snake_case")]
pub enum Detail {
    Fleet {
        affected_nodes: usize,
    },
    Node {
        alias: String,
        longest_gap: Option<Gap>,
    },
}

#[derive(Clone, Copy, Debug, Serialize, PartialEq, Eq)]
pub struct Gap {
    pub start: u64,
    pub end: u64,
}
