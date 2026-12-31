use super::{
    History, MINUTE, NodePeak, Range,
    api::ApiReport,
    capacity,
    flush::{Bucket, Frame, NodeBucket, Samples, Silence},
    refusals::RefusalTotals,
    rollup::{Totals, Traffic},
};
use crate::{Fault, Store};
use anyhow::{Result, ensure};
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use serde::{Deserialize, Serialize};
use std::{collections::BTreeMap, num::NonZeroU64};

#[derive(Clone, Copy, Serialize)]
pub struct CollectionMinutes {
    pub expected: u64,
    pub collected: u64,
}

impl CollectionMinutes {
    // A positive value is evidence even in a partial period. Zero requires
    // uninterrupted observation and at least one eligible closed minute.
    fn measured_timeout(self, samples: &Samples, value: u64) -> Option<u64> {
        (value > 0
            || (samples.expected > 0 && samples.unverified == 0 && self.collected == self.expected))
            .then_some(value)
    }
}

#[derive(Serialize)]
pub struct Coverage {
    pub observed_minutes: u64,
    pub heartbeat_minutes: u64,
    pub sampled_minutes: u64,
    #[serde(flatten)]
    pub detail: Detail,
}

#[derive(Serialize)]
#[serde(tag = "scope", rename_all = "snake_case")]
pub enum Detail {
    Fleet {
        timed_out_nodes: Option<u64>,
        max_node_timeout_seconds: Option<u64>,
    },
    Node {
        alias: String,
        timeout_seconds: Option<u64>,
    },
}

impl Samples {
    fn report(self, detail: Detail) -> Coverage {
        Coverage {
            observed_minutes: self.expected,
            heartbeat_minutes: self.heartbeats,
            sampled_minutes: self.sampled,
            detail,
        }
    }
}

impl NodeBucket {
    fn report(self, start: u64, observation: CollectionMinutes) -> Period {
        let coverage = self.alias.map(|alias| {
            let timeout_seconds =
                observation.measured_timeout(&self.coverage, self.timeout_seconds);
            self.coverage.report(Detail::Node {
                alias,
                timeout_seconds,
            })
        });
        Period::new(start, coverage, observation, None, self.totals)
    }
}

impl Bucket {
    fn preview(mut self, range: Range, start: u64, frames: &[Frame<'_>]) -> Self {
        for frame in frames.iter().filter(|f| range.start(f.live.start) == start) {
            self.add(frame, start);
        }
        self
    }

    fn observation(&self, range: Range, start: u64, now: u64) -> CollectionMinutes {
        CollectionMinutes {
            expected: (now - start).min(range.layout().1) / MINUTE,
            collected: self.observed,
        }
    }

    fn report(mut self, range: Range, start: u64, now: u64, node: Option<&str>) -> Period {
        let observation = self.observation(range, start, now);
        if let Some(id) = node {
            return self
                .nodes
                .remove(id)
                .unwrap_or_default()
                .report(start, observation);
        }
        let coverage = self.nodes.values().any(|n| n.alias.is_some()).then(|| {
            let timed_out_nodes = self
                .nodes
                .values()
                .filter(|n| n.timeout_seconds > 0)
                .count() as u64;
            let timed_out_nodes = observation.measured_timeout(&self.coverage, timed_out_nodes);
            let max_node_timeout_seconds = timed_out_nodes
                .and_then(|_| self.nodes.values().map(|node| node.timeout_seconds).max());
            self.coverage.report(Detail::Fleet {
                timed_out_nodes,
                max_node_timeout_seconds,
            })
        });
        let api = self.api.report(self.observed > 0);
        Period::new(start, coverage, observation, api, self.fleet)
    }
}

impl Range {
    fn buckets(self, store: &impl Store, now: u64) -> Result<impl Iterator<Item = (u64, Bucket)>> {
        let first = self.first(now);
        let last = self.start(now);
        let width = self.layout().1;
        let count = (last - first) / width + 1;
        let mut records: BTreeMap<_, _> = self
            .scan_from(store, first, usize::try_from(count)?)?
            .into_iter()
            .collect();
        // A later heartbeat can prove silence in an earlier period, even
        // across gaps. Decode only one fleet bucket at a time, newest first.
        Ok((0..count).map(move |offset| {
            let start = last - offset * width;
            let key = self.key(start);
            (start, Bucket::decode(&key, records.remove(&key).as_deref()))
        }))
    }

    fn scan_from(
        self,
        store: &impl Store,
        start: u64,
        limit: usize,
    ) -> Result<Vec<(String, String)>> {
        // scan_after excludes its cursor. Start just before the first UTC
        // period so expired rows awaiting the next flush cannot displace it.
        let prefix = self.layout().0;
        let after = start.checked_sub(1).map(|at| format!("{prefix}{at:020}"));
        store.scan_after(prefix, after.as_deref(), Some(limit))
    }
}

impl History {
    pub fn today(&self, store: &impl Store, now: u64) -> Result<Period> {
        let range = Range::Days;
        let start = range.start(now);
        Ok(Bucket::read(store, &range.key(start))?
            .preview(range, start, &self.frames(store, now))
            .report(range, start, now, None))
    }

    pub fn report(
        &self,
        store: &impl Store,
        now: u64,
        range: Range,
        node: Option<&[u8; 32]>,
    ) -> Result<Report> {
        let frames = self.frames(store, now);
        let mut ranking = capacity::Ranking::default();
        let mut reported_batch_drops = 0;
        let node = node.map(|id| URL_SAFE_NO_PAD.encode(id));
        let mut periods = Vec::new();
        let width = range.layout().1;
        let mut preceding = BTreeMap::new();
        for (start, bucket) in range.buckets(store, now)? {
            let mut bucket = bucket.preview(range, start, &frames);
            bucket.include_silence(&preceding, start, width);
            if bucket.observed > 0 {
                preceding = std::mem::take(&mut bucket.preceding);
            }
            if node.is_none() {
                // The first surviving batch can report drops from an earlier UTC
                // period. Only the fleet report can surface them without guessing
                // which minutes or relays lost data.
                reported_batch_drops += bucket.dropped_batches;
                if matches!(range, Range::Hours) {
                    ranking.add(&bucket);
                }
            }
            periods.push(bucket.report(range, start, now, node.as_deref()));
        }
        periods.reverse();
        Ok(Report {
            periods,
            reported_batch_drops: NonZeroU64::new(reported_batch_drops),
            capacity: ranking.report(),
        })
    }

    pub fn compare(
        &self,
        store: &impl Store,
        now: u64,
        range: Range,
        start: u64,
    ) -> Result<BTreeMap<String, Period>> {
        ensure!(
            range.start(start) == start && (range.first(now)..=now).contains(&start),
            Fault::Invalid
        );
        let frames = self.frames(store, now);
        let mut bucket = Bucket::read(store, &range.key(start))?.preview(range, start, &frames);
        let observation = bucket.observation(range, start, now);
        if start < range.start(now) && observation.collected < observation.expected {
            let width = range.layout().1;
            let preceding = next_silence(store, range, start + width, &frames)?;
            bucket.include_silence(&preceding, start, width);
        }
        Ok(bucket
            .nodes
            .into_iter()
            .map(|(id, node)| (id, node.report(start, observation)))
            .collect())
    }
}

impl Bucket {
    fn include_silence(&mut self, preceding: &BTreeMap<String, Silence>, start: u64, width: u64) {
        for (id, silence) in preceding {
            let seconds = (start + width).saturating_sub(silence.since.max(start));
            if seconds > 0 {
                let node = self.nodes.entry(id.clone()).or_default();
                node.alias.get_or_insert_with(|| silence.alias.clone());
                node.timeout_seconds += seconds;
            }
        }
    }
}

// A sparse historical comparison needs only its next occupied row. Pending
// minutes always follow committed ones, even after a transaction retry.
fn next_silence(
    store: &impl Store,
    range: Range,
    end: u64,
    frames: &[Frame<'_>],
) -> Result<BTreeMap<String, Silence>> {
    #[derive(Default, Deserialize)]
    struct Edge {
        #[serde(default)]
        preceding: BTreeMap<String, Silence>,
    }
    if let Some((key, raw)) = range.scan_from(store, end, 1)?.pop() {
        let edge = serde_json::from_str::<Edge>(&raw).unwrap_or_else(|error| {
            tracing::warn!(event="monitor_silence_unavailable",key,%error);
            Edge::default()
        });
        return Ok(edge.preceding);
    }
    let mut next = Bucket::default();
    if let Some(frame) = frames.iter().find(|frame| frame.live.start >= end) {
        next.add(frame, range.start(frame.live.start));
    }
    Ok(next.preceding)
}

#[derive(Serialize)]
pub struct Report {
    pub periods: Vec<Period>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub reported_batch_drops: Option<NonZeroU64>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub capacity: Option<capacity::Summary>,
}

#[derive(Serialize)]
pub struct Period {
    pub start: u64,
    pub coverage: Option<Coverage>,
    pub observation: CollectionMinutes,
    pub api: Option<ApiReport>,
    pub relay: Option<Relay>,
}

#[derive(Serialize)]
pub struct Relay {
    pub peak_active_sessions: u64,
    pub peak_resident_shares: u64,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub peak_5s: Option<NodePeak>,
    pub full_pool_samples: Option<u64>,
    pub traffic: Option<Bandwidth>,
}

#[derive(Serialize)]
pub struct Bandwidth {
    pub egress_bytes: String,
    pub average_egress_bps: u64,
    pub peak_egress_bps: u64,
    pub peak_capacity_mbps: Option<u32>,
    pub sampled_seconds: u64,
    pub high_load_seconds: u64,
    pub admission_refusals: u64,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub connection_refusals: Option<RefusalTotals>,
}

impl Period {
    fn new(
        start: u64,
        coverage: Option<Coverage>,
        observation: CollectionMinutes,
        api: Option<ApiReport>,
        totals: Totals,
    ) -> Self {
        Self {
            start,
            coverage,
            observation,
            api,
            relay: (totals.reporting_minutes > 0).then(|| Relay {
                peak_active_sessions: totals.peak_active_sessions,
                peak_resident_shares: totals.peak_resident_shares,
                peak_5s: totals.peak_5s,
                full_pool_samples: totals.full_pool_samples,
                traffic: totals.traffic.map(Bandwidth::from),
            }),
        }
    }
}

impl From<Traffic> for Bandwidth {
    fn from(value: Traffic) -> Self {
        Self {
            egress_bytes: value.egress_bytes.to_string(),
            average_egress_bps: value.average_bps(),
            peak_egress_bps: value.peak_egress_bps,
            peak_capacity_mbps: value.peak_capacity_mbps,
            sampled_seconds: value.sampled_seconds,
            high_load_seconds: value.high_load_seconds,
            admission_refusals: value.admission_refusals,
            connection_refusals: value.connection_refusals,
        }
    }
}
