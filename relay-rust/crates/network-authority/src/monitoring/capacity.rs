use super::{HOUR, flush::Bucket};
use crate::RelaySample;
use serde::{Deserialize, Serialize};
use std::{cmp::Ordering, collections::BTreeMap};

const MAX_LEADERS: usize = 3;

#[derive(Clone, Copy, Debug, Eq, Ord, PartialEq, PartialOrd, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub(super) enum Resolution {
    Heartbeat,
    FiveSeconds,
}

#[derive(Clone, Copy, Serialize, Deserialize)]
pub(super) struct Peak {
    bps: u64,
    capacity_mbps: u32,
    window: Resolution,
    start: u64,
}

impl Peak {
    pub fn observe(into: &mut Option<Self>, bps: u64, sample: &RelaySample, window: Resolution) {
        let next = Self {
            bps,
            capacity_mbps: sample.capacity_mbps,
            window,
            start: sample.reported_at / HOUR * HOUR,
        };
        if next.capacity_mbps > 0 && into.is_none_or(|old| next.prefer(old)) {
            *into = Some(next);
        }
    }

    // A resize can move the highest utilization away from the highest rate,
    // even between two receipts in the same minute.
    fn utilization(self, other: Self) -> Ordering {
        (u128::from(self.bps) * u128::from(other.capacity_mbps))
            .cmp(&(u128::from(other.bps) * u128::from(self.capacity_mbps)))
    }

    fn prefer(self, other: Self) -> bool {
        self.utilization(other)
            .then(self.start.cmp(&other.start))
            .then(self.window.cmp(&other.window))
            .is_gt()
    }

    pub fn merge(self, into: &mut Option<Self>) {
        if into.is_none_or(|old| self.prefer(old)) {
            *into = Some(self);
        }
    }
}

// All relays already travel with each hour. Derive rankings on demand,
// including durations outside a node's busiest hour.
#[derive(Default)]
pub(super) struct Ranking(BTreeMap<String, Leader>);

impl Ranking {
    pub fn add(&mut self, bucket: &Bucket) {
        for (id, node) in &bucket.nodes {
            let Some(peak) = node.peak else { continue };
            let leader = self.0.entry(id.clone()).or_insert_with(|| Leader {
                node_key: id.clone(),
                alias: node.alias.clone(),
                peak,
                high_load_seconds: None,
            });
            if peak.prefer(leader.peak) {
                leader.peak = peak;
                leader.alias.clone_from(&node.alias);
            }
            if let Some(traffic) = &node.totals.traffic {
                *leader.high_load_seconds.get_or_insert(0) += traffic.high_load_seconds;
            }
        }
    }
    pub fn report(self) -> Option<Summary> {
        let mut leaders: Vec<_> = self.0.into_values().collect();
        // Rank the whole window before truncating. A brief burst must not
        // displace a relay that spent hours near capacity.
        leaders.sort_by(|a, b| b.cmp_load(a));
        leaders.truncate(MAX_LEADERS);
        (!leaders.is_empty()).then_some(Summary { leaders })
    }
}

#[derive(Serialize)]
pub struct Summary {
    leaders: Vec<Leader>,
}
#[derive(Serialize)]
struct Leader {
    node_key: String,
    alias: Option<String>,
    peak: Peak,
    high_load_seconds: Option<u64>,
}

impl Leader {
    fn cmp_load(&self, other: &Self) -> Ordering {
        // A burst without a usable interval can still rank by peak.
        // Only the ordering treats missing time like zero.
        self.high_load_seconds
            .unwrap_or_default()
            .cmp(&other.high_load_seconds.unwrap_or_default())
            .then_with(|| self.peak.utilization(other.peak))
    }
}
