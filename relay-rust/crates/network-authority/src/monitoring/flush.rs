use super::{
    HOUR, History, MINUTE, Minute, Range,
    activity::{self, Live},
    api::ApiRollup,
    capacity::Peak,
    heartbeat::Cursor,
    rollup::{RelayMinute, Totals},
};
use crate::{Store, store::save};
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
    pub dropped_batches: u64,
    #[serde(default, skip_serializing_if = "BTreeMap::is_empty")]
    pub preceding: BTreeMap<String, Silence>,
    pub nodes: BTreeMap<String, NodeBucket>,
}

// The first closed sample can confirm silence in preceding UTC periods.
// Only its left edge is needed. The right edge is the bucket boundary.
#[derive(Serialize, Deserialize)]
pub(super) struct Silence {
    pub alias: String,
    pub since: u64,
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
    pub unverified: u64,
}

impl Samples {
    fn observe(&mut self, received: bool, sampled: bool, verified: bool) {
        self.expected += 1;
        self.heartbeats += u64::from(received);
        self.sampled += u64::from(sampled);
        self.unverified += u64::from(!verified);
    }
}

#[derive(Serialize)]
struct ClosedSlot<'a> {
    #[serde(flatten)]
    live: &'a Live,
    cursor: &'a Cursor,
}

pub(super) struct Frame<'a> {
    pub live: Live,
    minute: &'a Minute,
    next: Option<Cursor>,
    nodes: BTreeMap<String, Reading<'a>>,
}

#[derive(Default)]
struct Reading<'a> {
    alias: Option<String>,
    receipt: Option<&'a RelayMinute>,
    overdue: Option<std::ops::Range<u64>>,
}

impl<'a> Frame<'a> {
    fn new(start: u64, minute: &'a Minute, closed: bool, previous: &Cursor) -> Self {
        let mut next = closed.then(|| Cursor::closing(start));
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
        for (id, member) in minute.members.iter() {
            let reading = nodes.entry(id.clone()).or_default();
            reading.alias = Some(member.alias.clone());
            if let Some(cursor) = &mut next {
                reading.overdue =
                    cursor.observe(previous, id, member, minute.first_at, reading.receipt);
            }
        }
        Self {
            live: Live::sample(start, minute),
            minute,
            next,
            nodes,
        }
    }
}

impl Bucket {
    pub fn read(store: &impl Store, key: &str) -> Result<Self> {
        Ok(Self::decode(key, store.get(key)?.as_deref()))
    }

    pub fn decode(key: &str, raw: Option<&str>) -> Self {
        let Some(raw) = raw else {
            return Self::default();
        };
        serde_json::from_str(raw).unwrap_or_else(|error| {
            tracing::warn!(event="monitor_period_discarded",key,%error);
            Self::default()
        })
    }

    pub fn add(&mut self, frame: &Frame<'_>, period_start: u64) {
        self.api.add(&frame.minute.api);
        self.fleet.add_fleet(frame.minute);
        self.observed += u64::from(frame.next.is_some());
        self.dropped_batches += frame.minute.dropped_batches;
        let mut expected = false;
        let mut received = true;
        let mut sampled = true;
        let mut verified = true;
        for (id, reading) in &frame.nodes {
            let node = self.nodes.entry(id.clone()).or_default();
            if let Some(receipt) = reading.receipt {
                receipt.project(&mut node.totals, &mut node.peak);
            }
            let Some(alias) = &reading.alias else {
                continue;
            };
            node.alias = Some(alias.clone());
            if frame.next.is_none() {
                continue;
            }
            let valid = reading.receipt.is_some_and(RelayMinute::sampled);
            node.coverage
                .observe(reading.receipt.is_some(), valid, reading.overdue.is_some());
            expected = true;
            received &= reading.receipt.is_some();
            sampled &= valid;
            let Some(overdue) = &reading.overdue else {
                verified = false;
                continue;
            };
            if overdue.start < period_start {
                self.preceding.insert(
                    id.clone(),
                    Silence {
                        alias: alias.clone(),
                        since: overdue.start,
                    },
                );
            }
            node.timeout_seconds += overdue.end.saturating_sub(overdue.start.max(period_start));
        }
        if expected {
            self.coverage.observe(received, sampled, verified);
        }
    }
}

impl History {
    // Preview and commit apply the same bounded sequence of minutes. Do not
    // synthesize empty intervals or schedule any I/O for a silent fleet.
    pub(super) fn frames(&self, store: &impl Store, until: u64) -> Vec<Frame<'_>> {
        // Defer recovery to the first closed frame. The triggering business
        // request never has to look up another relay's status.
        let restored = (self.cursor.end == 0)
            .then(|| Cursor::resume(store, &self.pending, until))
            .flatten();
        let mut frames: Vec<Frame<'_>> = Vec::new();
        for (&start, minute) in self.pending.range(..=until) {
            let closed = start + MINUTE <= until;
            let previous = frames
                .last()
                .and_then(|f| f.next.as_ref())
                .or(restored.as_ref())
                .unwrap_or(&self.cursor);
            frames.push(Frame::new(start, minute, closed, previous));
        }
        frames
    }

    pub fn persist(&self, store: &mut impl Store, through: u64) -> Result<Option<Cursor>> {
        let mut next = None;
        for frame in self.frames(store, through + MINUTE) {
            let Some(cursor) = &frame.next else { break };
            let at = frame.live.start;
            for range in [Range::Hours, Range::Days] {
                let key = range.key(at);
                let mut bucket = Bucket::read(store, &key)?;
                bucket.add(&frame, range.start(at));
                save(store, &key, &bucket)?;
            }
            save(
                store,
                &activity::key(at),
                &ClosedSlot {
                    live: &frame.live,
                    cursor,
                },
            )?;
            next = frame.next;
        }
        if next.is_some() && self.pruned_hour != Some(through / HOUR) {
            for range in [Range::Hours, Range::Days] {
                let first = range.first(through);
                if first > 0 {
                    // delete_range includes both endpoints.
                    store.delete_range(range.layout().0, &range.key(first - 1))?;
                }
            }
        }
        Ok(next)
    }

    // Only a successful outer transactionSync guarantees the writes committed.
    pub fn committed(&mut self, next: Option<Cursor>) -> usize {
        let Some(cursor) = next.filter(|next| next.end > self.cursor.end) else {
            return 0;
        };
        let before = self.pending.len();
        self.pending.retain(|&at, _| at >= cursor.end);
        self.pruned_hour = Some((cursor.end - MINUTE) / HOUR);
        self.cursor = cursor;
        before - self.pending.len()
    }
}
