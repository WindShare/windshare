use super::{
    History, MINUTE, NodePeak, Range,
    api::ApiReport,
    capacity,
    flush::{Bucket, Frame, NodeBucket, Samples},
    refusals::RefusalTotals,
    rollup::{Totals, Traffic},
};
use crate::{Fault, Store};
use anyhow::{Result, ensure};
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use serde::Serialize;
use std::collections::BTreeMap;

#[derive(Clone, Copy, Serialize)]
pub struct CollectionMinutes {
    pub expected: u64,
    pub collected: u64,
}

impl CollectionMinutes {
    // A positive value is evidence even in a partial period. Zero requires
    // uninterrupted observation and at least one eligible closed minute.
    fn measured_timeout(self, samples: &Samples, value: u64) -> Option<u64> {
        (value > 0 || (samples.expected > 0 && self.collected == self.expected)).then_some(value)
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
    fn preview(store: &impl Store, range: Range, start: u64, frames: &[Frame<'_>]) -> Result<Self> {
        let mut bucket = Self::read(store, &range.key(start))?;
        for frame in frames.iter().filter(|f| range.start(f.live.start) == start) {
            bucket.add(frame, start);
        }
        Ok(bucket)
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
            self.coverage.report(Detail::Fleet { timed_out_nodes })
        });
        let api = self.api.report(self.observed > 0);
        Period::new(start, coverage, observation, api, self.fleet)
    }
}

impl History {
    pub fn today(&self, store: &impl Store, now: u64) -> Result<Period> {
        let range = Range::Days;
        let start = range.start(now);
        Ok(
            Bucket::preview(store, range, start, &self.frames(now))?
                .report(range, start, now, None),
        )
    }

    pub fn report(
        &self,
        store: &impl Store,
        now: u64,
        range: Range,
        node: Option<&[u8; 32]>,
    ) -> Result<Report> {
        let frames = self.frames(now);
        let mut ranking = capacity::Ranking::default();
        let node = node.map(|id| URL_SAFE_NO_PAD.encode(id));
        let mut periods = Vec::new();
        for start in (range.first(now)..=now).step_by(usize::try_from(range.layout().1)?) {
            let bucket = Bucket::preview(store, range, start, &frames)?;
            if matches!(range, Range::Hours) && node.is_none() {
                ranking.add(&bucket);
            }
            periods.push(bucket.report(range, start, now, node.as_deref()));
        }
        Ok(Report {
            periods,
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
        let bucket = Bucket::preview(store, range, start, &self.frames(now))?;
        let observation = bucket.observation(range, start, now);
        Ok(bucket
            .nodes
            .into_iter()
            .map(|(id, node)| (id, node.report(start, observation)))
            .collect())
    }
}

#[derive(Serialize)]
pub struct Report {
    pub periods: Vec<Period>,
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
