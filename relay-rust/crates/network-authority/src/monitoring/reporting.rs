use super::{
    MINUTE,
    capacity::Capacity,
    collection::{Collection, CollectionMinutes, Gaps, Minutes},
    report::Window,
    rollup::Minute,
    roster::Roster,
    runs::{Interval, Runs},
};
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use serde::{Deserialize, Serialize};

// A corrupt node row erases its local counters even if the fleet batch is
// intact. Resume coverage only after the first new verified receipt.
#[derive(Default, Serialize, Deserialize)]
enum Baseline {
    #[default]
    Intact,
    Discarded,
    Recovered(u64),
}

impl Baseline {
    fn intact(&self) -> bool {
        matches!(self, Self::Intact)
    }
}

#[derive(Default, Serialize, Deserialize)]
pub(super) struct Receipts {
    #[serde(default, skip_serializing_if = "Baseline::intact")]
    baseline: Baseline,
    observed: Minutes,
    sampled: Minutes,
    #[serde(default)]
    partial: u64,
}

impl Receipts {
    pub fn discarded() -> Self {
        Self {
            baseline: Baseline::Discarded,
            ..Self::default()
        }
    }

    pub fn is_empty(&self) -> bool {
        self.observed.is_empty() && self.baseline.intact()
    }

    pub fn observe(&mut self, at: u64, sampled: bool) {
        if matches!(self.baseline, Baseline::Discarded) {
            self.baseline = Baseline::Recovered(at);
        }
        self.observed.include(at, at + MINUTE);
        if sampled {
            self.sampled.include(at, at + MINUTE);
        }
    }

    pub fn fleet(&mut self, at: u64, roster: &Roster, minute: &Minute) {
        let mut any = false;
        let mut complete = true;
        let mut sampled = true;
        for (id, _) in roster.active(at) {
            if let Some(relay) = minute.relays.get(id) {
                any = true;
                sampled &= relay.sampled();
            } else {
                complete = false;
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
        subject: &mut Subject<'_>,
        window: Window,
        collection: &Collection,
    ) -> Option<Coverage> {
        let node = subject.key();
        let restricted = match (node, self.baseline) {
            (Some(_), Baseline::Discarded) => Some(Minutes::default()),
            (Some(_), Baseline::Recovered(at)) => Some(collection.collected.since(at)),
            _ => None,
        };
        let collected = restricted.as_ref().unwrap_or(&collection.collected);
        let mut expected = Minutes::default();
        let mut alias = None;
        for (_, name, from, until) in roster.during(node, window.start, window.end()) {
            // A newly enabled relay remains visible while its first minute is open.
            alias = Some(name);
            expected.include(from, until.min(window.closed_end()));
        }
        let alias = alias?;
        let counts = collection.report_with(&expected, collected);
        // Timeout evidence lives in the fleet projection. Missing or damaged
        // node counters cannot create an incident or erase a verified one.
        let measured = collection.timeouts.as_ref();
        let (seconds, detail) = match subject {
            Subject::Fleet { gaps, .. } => {
                if counts.collected < counts.expected {
                    gaps.extend(&expected, collection);
                }
                (
                    measured.map(|t| t.seconds),
                    Detail::Fleet {
                        timed_out_nodes: measured.map_or(0, |t| t.nodes.len()),
                    },
                )
            }
            Subject::Node { key, timeouts } => {
                let runs = measured
                    .filter(|t| !t.nodes.is_empty())
                    .and_then(|t| t.nodes.get(&URL_SAFE_NO_PAD.encode(key)))
                    .copied();
                if let Some(runs) = runs {
                    runs.append(timeouts);
                }
                (
                    measured.map(|_| runs.map_or(0, |r| r.seconds)),
                    Detail::Node {
                        alias: alias.to_owned(),
                        longest_timeout: runs.map(|r| r.longest),
                    },
                )
            }
        };
        Some(Coverage {
            timeout_seconds: seconds.filter(|&n| n > 0 || counts.collected > 0),
            collection: counts,
            heartbeat_minutes: self
                .observed
                .overlap(collected)
                .saturating_sub(self.partial),
            sampled_minutes: self.sampled.overlap(collected),
            detail,
        })
    }
}

#[derive(Debug, Serialize, PartialEq, Eq)]
pub struct Coverage {
    pub collection: CollectionMinutes,
    pub heartbeat_minutes: u64,
    pub sampled_minutes: u64,
    pub timeout_seconds: Option<u64>,
    #[serde(flatten)]
    pub detail: Detail,
}

#[derive(Debug, Serialize, PartialEq, Eq)]
#[serde(tag = "scope", rename_all = "snake_case")]
pub enum Detail {
    Fleet {
        timed_out_nodes: usize,
    },
    Node {
        alias: String,
        longest_timeout: Option<Interval>,
    },
}

pub(super) enum Subject<'a> {
    Fleet {
        gaps: Gaps,
        capacity: Capacity,
    },
    Node {
        key: &'a [u8; 32],
        timeouts: Option<Runs>,
    },
}

impl<'a> Subject<'a> {
    pub fn fleet() -> Self {
        Self::Fleet {
            gaps: Gaps::default(),
            capacity: Capacity::default(),
        }
    }

    pub fn node(key: &'a [u8; 32]) -> Self {
        Self::Node {
            key,
            timeouts: None,
        }
    }

    pub fn key(&self) -> Option<&'a [u8; 32]> {
        match self {
            Self::Fleet { .. } => None,
            Self::Node { key, .. } => Some(key),
        }
    }
}
