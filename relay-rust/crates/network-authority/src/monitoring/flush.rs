use super::{
    HOUR, History, MINUTE, Minute, Range,
    activity::{self, Live},
    api::ApiRollup,
    capacity::Peak,
    rollup::{RelayMinute, Totals},
};
use crate::{
    Store,
    nodes::REPORT_STALE_SECONDS,
    store::{load, save},
};
use anyhow::Result;
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use serde::{Deserialize, Serialize};
use std::collections::BTreeMap;

// The entire fleet shares a row per period. Its size depends on membership,
// never on the number of heartbeats, outages, or API requests.
#[derive(Default, Serialize, Deserialize)]
pub(super) struct Bucket {
    pub api: ApiRollup,
    pub fleet: Totals,
    pub coverage: Samples,
    pub observed: u64,
    pub nodes: BTreeMap<String, NodeBucket>,
}

#[derive(Default, Serialize, Deserialize)]
pub(super) struct NodeBucket {
    pub alias: Option<String>,
    pub totals: Totals,
    pub peak: Option<Peak>,
    pub coverage: Samples,
    pub timeout_seconds: u64,
}

#[derive(Default, Serialize, Deserialize)]
pub(super) struct Samples {
    pub expected: u64,
    pub heartbeats: u64,
    pub sampled: u64,
}

impl Samples {
    fn observe(&mut self, received: bool, sampled: bool) {
        self.expected += 1;
        self.heartbeats += u64::from(received);
        self.sampled += u64::from(sampled);
    }
}

pub(super) struct Frame<'a> {
    pub live: Live,
    minute: &'a Minute,
    closed: bool,
    nodes: BTreeMap<String, Reading<'a>>,
}

#[derive(Default)]
struct Reading<'a> {
    alias: Option<String>,
    receipt: Option<&'a RelayMinute>,
    timeout: u64,
}

impl<'a> Frame<'a> {
    fn new(start: u64, minute: &'a Minute, closed: bool, previous: Option<&Live>) -> Self {
        let mut live = Live::sample(start, minute);
        let mut nodes: BTreeMap<_, _> = minute
            .relays
            .iter()
            .map(|(id, relay)| {
                (
                    URL_SAFE_NO_PAD.encode(id),
                    Reading {
                        receipt: Some(relay),
                        ..Reading::default()
                    },
                )
            })
            .collect();
        for (id, name) in minute.members.iter() {
            let reading = nodes.entry(id.clone()).or_default();
            reading.alias = Some(name.clone());
            if !closed {
                continue;
            }
            // Missing minutes break evidence. Natural minute boundaries and
            // retries must never turn a 61-second interval into an outage.
            let baseline = previous
                .and_then(|slot| slot.latest.get(id))
                .copied()
                .unwrap_or(start);
            let end = reading
                .receipt
                .map_or(start + MINUTE, |receipt| receipt.first);
            reading.timeout =
                end.saturating_sub(start.max(baseline.saturating_add(REPORT_STALE_SECONDS)));
            live.latest.insert(
                id.clone(),
                reading.receipt.map_or(baseline, |receipt| receipt.last),
            );
        }
        Self {
            live,
            minute,
            closed,
            nodes,
        }
    }
}

impl Bucket {
    pub fn read(store: &impl Store, key: &str) -> Result<Self> {
        match load::<Self>(store, key) {
            Ok(bucket) => Ok(bucket.unwrap_or_default()),
            Err(error) if error.is::<serde_json::Error>() => {
                tracing::warn!(event="monitor_period_discarded",key,%error);
                Ok(Self::default())
            }
            Err(error) => Err(error),
        }
    }

    pub fn add(&mut self, frame: &Frame<'_>) {
        self.api.add(&frame.minute.api);
        self.fleet.add_fleet(frame.minute);
        self.observed += u64::from(frame.closed);
        let mut expected = false;
        let mut received = true;
        let mut sampled = true;
        for (id, reading) in &frame.nodes {
            let node = self.nodes.entry(id.clone()).or_default();
            if let Some(receipt) = reading.receipt {
                receipt.project(&mut node.totals, &mut node.peak);
            }
            if let Some(alias) = &reading.alias {
                node.alias = Some(alias.clone());
                if frame.closed {
                    let valid = reading.receipt.is_some_and(RelayMinute::sampled);
                    node.coverage.observe(reading.receipt.is_some(), valid);
                    node.timeout_seconds += reading.timeout;
                    expected = true;
                    received &= reading.receipt.is_some();
                    sampled &= valid;
                }
            }
        }
        if expected {
            self.coverage.observe(received, sampled);
        }
    }
}

impl History {
    // Preview and commit apply the same bounded sequence of minutes. Do not
    // synthesize empty intervals or schedule any I/O for a silent fleet.
    pub(super) fn frames(&self, store: &impl Store, until: u64) -> Vec<Frame<'_>> {
        let mut frames: Vec<Frame<'_>> = Vec::new();
        for (&start, minute) in self.pending.range(..=until) {
            let previous = start.checked_sub(MINUTE);
            let closed = start + MINUTE <= until;
            // An open minute contributes gauges, never a timeout. Previewing
            // it needs only the requested period, even after a cold start.
            let saved = if closed && frames.is_empty() {
                previous.and_then(|at| Live::read(store, at))
            } else {
                None
            };
            let last = frames
                .last()
                .map(|f| &f.live)
                .or(saved.as_ref())
                .filter(|f| Some(f.start) == previous);
            frames.push(Frame::new(start, minute, closed, last));
        }
        frames
    }

    pub fn persist(&self, store: &mut impl Store, through: u64) -> Result<usize> {
        if through < self.sealed_until {
            return Ok(0);
        }
        let frames = self.frames(store, through + MINUTE);
        let mut count = 0;
        for frame in frames.iter().filter(|f| f.closed) {
            let at = frame.live.start;
            for range in [Range::Hours, Range::Days] {
                let key = range.key(at);
                let mut bucket = Bucket::read(store, &key)?;
                bucket.add(frame);
                save(store, &key, &bucket)?;
            }
            save(store, &activity::key(at), &frame.live)?;
            count += 1;
        }
        if count > 0 && self.pruned_hour != Some(through / HOUR) {
            for range in [Range::Hours, Range::Days] {
                let first = range.first(through);
                if first > 0 {
                    // delete_range includes both endpoints.
                    store.delete_range(range.layout().0, &range.key(first - 1))?;
                }
            }
        }
        Ok(count)
    }

    // Only a successful outer transactionSync guarantees the writes committed.
    pub fn committed(&mut self, through: u64) {
        if through >= self.sealed_until {
            self.sealed_until = through + MINUTE;
            self.pruned_hour = Some(through / HOUR);
            self.pending.retain(|&at, _| at > through);
        }
    }
}
