use super::{
    FLEET, History, MINUTE, NodePeak, Range,
    api::ApiReport,
    bucket_key, decode_totals, read_totals, record_key,
    refusals::RefusalTotals,
    rollup::{Totals, Traffic},
};
use crate::{Fault, Store, fleet::topology::public_key};
use anyhow::{Result, ensure};
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use serde::Serialize;
use std::collections::BTreeMap;

#[derive(Clone, Copy)]
struct Window {
    start: u64,
    width: u64,
    now: u64,
}

impl Window {
    fn minutes(self) -> std::ops::RangeInclusive<u64> {
        self.start..=self.now.min(self.start + self.width - 1)
    }

    fn coverage(self, reported: bool, complete: u64) -> Coverage {
        let elapsed = (self.now - self.start).min(self.width) / MINUTE;
        if !reported && elapsed > 0 {
            Coverage::None
        } else if complete < elapsed {
            Coverage::Partial { complete, elapsed }
        } else if elapsed < self.width / MINUTE {
            Coverage::Collecting { minutes: elapsed }
        } else {
            Coverage::Complete { minutes: elapsed }
        }
    }
}

impl History {
    // The overview shares the daily projection without reading the rest of
    // the retention window or enumerating per-node history.
    pub fn today(&self, store: &impl Store, now: u64) -> Result<Period> {
        let (prefix, width, _) = Range::Days.layout();
        let start = now / width * width;
        let window = Window { start, width, now };
        self.read_period(store, prefix, window, None)
    }

    pub fn report(
        &self,
        store: &impl Store,
        now: u64,
        range: Range,
        node: Option<&[u8; 32]>,
    ) -> Result<Vec<Period>> {
        let (prefix, width, _) = range.layout();
        (range.first(now)..=now)
            .step_by(usize::try_from(width)?)
            .map(|start| self.read_period(store, prefix, Window { start, width, now }, node))
            .collect()
    }

    fn read_period(
        &self,
        store: &impl Store,
        prefix: &str,
        window: Window,
        node: Option<&[u8; 32]>,
    ) -> Result<Period> {
        let totals = read_totals(store, &record_key(prefix, window.start, node))?;
        self.period(store, window, node, totals)
    }

    pub fn compare(
        &self,
        store: &impl Store,
        now: u64,
        range: Range,
        start: u64,
    ) -> Result<BTreeMap<String, Period>> {
        let (prefix, width, _) = range.layout();
        ensure!(
            start.is_multiple_of(width) && (range.first(now)..=now).contains(&start),
            Fault::Invalid
        );
        let window = Window { start, width, now };
        let scope = format!("{}/", bucket_key(prefix, start));
        // Historical membership includes retired relays and nodes whose first
        // observation has not been flushed. Today's roster describes neither.
        let mut nodes = BTreeMap::new();
        for (id, raw) in store.scan(&scope, None)? {
            let Some(suffix) = id.strip_prefix(&scope) else {
                continue;
            };
            if suffix == FLEET {
                continue;
            }
            let Ok(node) = public_key(suffix) else {
                tracing::warn!(event = "monitor_invalid_node_record", id);
                continue;
            };
            nodes.insert(node, decode_totals(&id, &raw));
        }
        for (_, minute) in self.pending.range(window.minutes()) {
            for node in minute.relays.keys() {
                nodes.entry(*node).or_default();
            }
        }
        let mut rows = BTreeMap::new();
        for (node, totals) in nodes {
            let period = self.period(store, window, Some(&node), totals)?;
            if period.relay.is_some() {
                rows.insert(URL_SAFE_NO_PAD.encode(node), period);
            }
        }
        tracing::debug!(
            event = "monitor_nodes_compared",
            start,
            width,
            nodes = rows.len()
        );
        Ok(rows)
    }

    fn period(
        &self,
        store: &impl Store,
        window: Window,
        node: Option<&[u8; 32]>,
        mut totals: Totals,
    ) -> Result<Period> {
        // The open minute contributes values but cannot cover an earlier gap.
        // Delayed flushes for closed minutes still count on both sides.
        let mut complete = totals.complete_minutes;
        for (&at, minute) in self.pending.range(window.minutes()) {
            let closed = at + MINUTE <= window.now;
            let expected = if closed && node.is_none() && !minute.relays.is_empty() {
                self.expected(store)?
            } else {
                0
            };
            minute.project(node, expected, &mut totals);
            if closed {
                complete = totals.complete_minutes;
            }
        }
        let coverage = window.coverage(totals.reporting_minutes > 0, complete);
        Ok(Period::new(window.start, coverage, totals))
    }
}

#[derive(Debug, Serialize, PartialEq, Eq)]
#[serde(tag = "state", rename_all = "snake_case")]
pub enum Coverage {
    None,
    Collecting { minutes: u64 },
    Partial { complete: u64, elapsed: u64 },
    Complete { minutes: u64 },
}

#[derive(Serialize)]
pub struct Period {
    pub start: u64,
    pub coverage: Coverage,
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
    fn new(start: u64, coverage: Coverage, totals: Totals) -> Self {
        Self {
            start,
            coverage,
            api: totals.api.report(),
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
