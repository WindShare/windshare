use super::{HOUR, Roster, rollup::Traffic};
use crate::{RelaySample, fleet::topology::public_key};
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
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
}

#[derive(Serialize, Deserialize)]
struct Candidate {
    node_key: String,
    peak: Peak,
}

#[derive(Default, Serialize, Deserialize)]
pub(super) struct Capacity {
    peaks: Vec<Candidate>,
    // Older hourly projections can contain traffic with no capacity index,
    // including the first part of the hour when collection started.
    sampled_seconds: u64,
    // Durations are additive, unlike maxima. A winner may spend most of its
    // overloaded time outside the hourly leaders. Missing differs from zero.
    high_seconds: BTreeMap<String, u64>,
}

impl Capacity {
    pub fn is_empty(&self) -> bool {
        self.peaks.is_empty()
    }

    pub fn observe(&mut self, node: &[u8; 32], peak: Peak, traffic: Option<&Traffic>) {
        let node_key = URL_SAFE_NO_PAD.encode(node);
        self.rank(&node_key, peak);
        if let Some(traffic) = traffic {
            self.sampled_seconds = self.sampled_seconds.saturating_add(traffic.sampled_seconds);
            self.add_seconds(node_key, traffic.high_load_seconds);
        }
    }

    fn add_seconds(&mut self, node: String, seconds: u64) {
        let total = self.high_seconds.entry(node).or_default();
        *total = total.saturating_add(seconds);
    }

    // With a fixed tie break across hours, a node outside an hour's top
    // three already has three distinct peers ahead of it for the whole day.
    fn rank(&mut self, node: &str, peak: Peak) {
        if let Some(index) = self.peaks.iter().position(|p| p.node_key == node) {
            if !peak.prefer(self.peaks[index].peak) {
                return;
            }
            self.peaks.remove(index);
        }
        let index = self.peaks.partition_point(|p| {
            p.peak
                .utilization(peak)
                .then_with(|| node.cmp(&p.node_key))
                .is_gt()
        });
        if index < MAX_LEADERS {
            self.peaks.insert(
                index,
                Candidate {
                    node_key: node.to_owned(),
                    peak,
                },
            );
            self.peaks.truncate(MAX_LEADERS);
        }
    }

    pub fn merge(&mut self, hour: Self) {
        self.sampled_seconds = self.sampled_seconds.saturating_add(hour.sampled_seconds);
        for candidate in hour.peaks {
            self.rank(&candidate.node_key, candidate.peak);
        }
        for (node, seconds) in hour.high_seconds {
            self.add_seconds(node, seconds);
        }
    }

    pub fn report(self, roster: &Roster, sampled_seconds: u64, now: u64) -> Option<Summary> {
        if self.is_empty() {
            return None;
        }
        tracing::debug!(
            event = "monitor_capacity_ranked",
            now,
            leaders = self.peaks.len(),
            sampled_nodes = self.high_seconds.len(),
            indexed_seconds = self.sampled_seconds,
            sampled_seconds,
        );
        let leaders = self
            .peaks
            .into_iter()
            .map(|Candidate { node_key, peak }| {
                let alias = public_key(&node_key).ok().and_then(|id| {
                    roster
                        .during(Some(&id), peak.start, peak.start + HOUR)
                        .last()
                        .map(|(_, name, _, _)| name.to_owned())
                });
                Leader {
                    high_load_seconds: self.high_seconds.get(&node_key).copied(),
                    node_key,
                    alias,
                    peak,
                }
            })
            .collect();
        Some(Summary {
            leaders,
            partial: self.sampled_seconds < sampled_seconds,
        })
    }
}

#[derive(Serialize)]
pub struct Summary {
    leaders: Vec<Leader>,
    partial: bool,
}

#[derive(Serialize)]
struct Leader {
    node_key: String,
    alias: Option<String>,
    peak: Peak,
    high_load_seconds: Option<u64>,
}
