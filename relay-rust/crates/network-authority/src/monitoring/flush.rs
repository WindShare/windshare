use super::{
    HOUR, History, MINUTE, Members, Minute, Range,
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
use std::{collections::BTreeMap, rc::Rc};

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

// Only the same collector can vouch for the absence of intervening heartbeats.
// Keep that evidence out of the live ring, which survives collector restarts.
#[derive(Default)]
pub struct Cursor {
    pub(super) end: u64,
    members: Rc<Members>,
    latest: BTreeMap<String, u64>,
}

impl Cursor {
    pub(super) fn after_loss(minute: u64) -> Self {
        Self {
            end: minute + MINUTE,
            ..Self::default()
        }
    }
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
    overdue: std::ops::Range<u64>,
}

impl<'a> Frame<'a> {
    fn new(start: u64, minute: &'a Minute, closed: bool, previous: &Cursor) -> Self {
        let mut next = closed.then(|| Cursor {
            end: start + MINUTE,
            members: Rc::clone(&minute.members),
            latest: BTreeMap::new(),
        });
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
        // A management change can disable and re-enable the same key between
        // two observations. Never bridge silence across a new membership snapshot.
        let continuous = Rc::ptr_eq(&previous.members, &minute.members);
        for (id, name) in minute.members.iter() {
            let reading = nodes.entry(id.clone()).or_default();
            reading.alias = Some(name.clone());
            let Some(cursor) = &mut next else {
                continue;
            };
            // Between commits in the same collector, an empty minute is quiet
            // even if nobody logs in. The last batch already counted up to its end.
            let baseline = previous
                .latest
                .get(id)
                .filter(|_| continuous)
                .copied()
                .unwrap_or(minute.first_at);
            let end = reading
                .receipt
                .map_or(start + MINUTE, |receipt| receipt.first);
            reading.overdue = previous
                .end
                .max(baseline.saturating_add(REPORT_STALE_SECONDS))
                ..end;
            cursor.latest.insert(
                id.clone(),
                reading.receipt.map_or(baseline, |receipt| receipt.last),
            );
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
        match load::<Self>(store, key) {
            Ok(bucket) => Ok(bucket.unwrap_or_default()),
            Err(error) if error.is::<serde_json::Error>() => {
                tracing::warn!(event="monitor_period_discarded",key,%error);
                Ok(Self::default())
            }
            Err(error) => Err(error),
        }
    }

    pub fn add(&mut self, frame: &Frame<'_>, period_start: u64) {
        self.api.add(&frame.minute.api);
        self.fleet.add_fleet(frame.minute);
        self.observed += u64::from(frame.next.is_some());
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
                if frame.next.is_some() {
                    let valid = reading.receipt.is_some_and(RelayMinute::sampled);
                    node.coverage.observe(reading.receipt.is_some(), valid);
                    // A quiet spell can cross UTC boundaries. Only charge
                    // the portion inside this row, never rewrite idle periods.
                    let overdue = &reading.overdue;
                    node.timeout_seconds +=
                        overdue.end.saturating_sub(overdue.start.max(period_start));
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
    pub(super) fn frames(&self, until: u64) -> Vec<Frame<'_>> {
        let mut frames: Vec<Frame<'_>> = Vec::new();
        for (&start, minute) in self.pending.range(..=until) {
            let closed = start + MINUTE <= until;
            let previous = frames
                .last()
                .and_then(|f| f.next.as_ref())
                .unwrap_or(&self.cursor);
            frames.push(Frame::new(start, minute, closed, previous));
        }
        frames
    }

    pub fn persist(&self, store: &mut impl Store, through: u64) -> Result<Option<Cursor>> {
        let mut next = None;
        for frame in self.frames(through + MINUTE) {
            if frame.next.is_none() {
                break;
            }
            let at = frame.live.start;
            for range in [Range::Hours, Range::Days] {
                let key = range.key(at);
                let mut bucket = Bucket::read(store, &key)?;
                bucket.add(&frame, range.start(at));
                save(store, &key, &bucket)?;
            }
            save(store, &activity::key(at), &frame.live)?;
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
