use super::{
    MINUTE,
    collection::{Collection, CollectionMinutes, Minutes},
    report::Window,
    rollup::Minute,
    roster::Roster,
};
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use serde::{Deserialize, Serialize};
use std::collections::BTreeSet;

// A corrupt node row erases the local evidence even if the fleet batch is
// intact. Resume gap attribution only after the first new verified receipt.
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
    #[serde(default, skip_serializing_if = "BTreeSet::is_empty")]
    missed: BTreeSet<String>,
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
        collection: &Collection,
    ) -> Option<Coverage> {
        let restricted = match (node, self.baseline) {
            (Some(_), Baseline::Discarded) => Some(collection.since(window.closed_end())),
            (Some(_), Baseline::Recovered(at)) => Some(collection.since(at)),
            _ => None,
        };
        let collection = restricted.as_ref().unwrap_or(collection);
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
            expected.include(from, to);
            if node.is_some() {
                alias = Some(name.to_owned());
            }
            // Partial fleet minutes already name the missing members. Only
            // infer total silence within proven collection runs. An unknown
            // minute must also split a node's longest confirmed gap.
            for (left, right) in collection.collected.during(from, to) {
                self.observed.gaps(left, right, |start, end| {
                    if node.is_none() {
                        missed.insert(URL_SAFE_NO_PAD.encode(id));
                    } else if longest
                        .is_none_or(|previous| end - start >= previous.end - previous.start)
                    {
                        longest = Some(Gap { start, end });
                    }
                });
            }
        }
        tracked.then(|| Coverage {
            collection: collection.report(&expected),
            heartbeat_minutes: self
                .observed
                .overlap(&collection.collected)
                .saturating_sub(self.partial),
            sampled_minutes: self.sampled.overlap(&collection.collected),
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
    pub collection: CollectionMinutes,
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
