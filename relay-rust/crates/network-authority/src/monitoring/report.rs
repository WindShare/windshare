use super::{
    FLEET, History, MINUTE, NodePeak, Range, Roster,
    api::ApiReport,
    bucket_key, capacity,
    collection::{Collection, CollectionMinutes, LongestGaps, Minutes},
    decode_totals, read_totals, record_key,
    refusals::RefusalTotals,
    reporting::{Coverage, Subject},
    rollup::{Totals, Traffic},
    runs::Interval,
};
use crate::{Fault, Store, fleet::topology::public_key};
use anyhow::{Result, ensure};
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use serde::Serialize;
use std::collections::BTreeMap;

#[derive(Clone, Copy)]
pub(super) struct Window {
    pub start: u64,
    range: Range,
    now: u64,
}

impl Window {
    fn until(self) -> u64 {
        self.start + self.range.layout().1
    }

    fn minutes(self) -> std::ops::RangeInclusive<u64> {
        self.start..=self.now.min(self.until() - 1)
    }

    pub fn closed_end(self) -> u64 {
        (self.now / MINUTE * MINUTE).min(self.until())
    }

    pub fn end(self) -> u64 {
        (self.now / MINUTE * MINUTE + MINUTE).min(self.until())
    }
}

impl History {
    // The overview shares the daily projection without reading the rest of
    // the retention window or enumerating per-node history.
    pub fn today(&self, store: &impl Store, now: u64) -> Result<Period> {
        let range = Range::Days;
        let (_, width, _) = range.layout();
        let start = now / width * width;
        let window = Window { start, range, now };
        self.read_period(
            store,
            self.roster(store)?.as_ref(),
            window,
            &mut Subject::fleet(),
        )
    }

    pub fn report(
        &self,
        store: &impl Store,
        now: u64,
        range: Range,
        node: Option<&[u8; 32]>,
    ) -> Result<Report> {
        let (_, width, _) = range.layout();
        let roster = self.roster(store)?;
        let mut subject = node.map_or_else(Subject::fleet, Subject::node);
        let periods: Vec<_> = (range.first(now)..=now)
            .step_by(usize::try_from(width)?)
            .map(|start| {
                self.read_period(store, &roster, Window { start, range, now }, &mut subject)
            })
            .collect::<Result<_>>()?;
        let (longest_timeout, longest_gaps, capacity) = match subject {
            Subject::Fleet { gaps, capacity } => {
                let sampled = periods
                    .iter()
                    .filter_map(|p| p.relay.as_ref()?.traffic.as_ref())
                    .fold(0_u64, |sum, t| sum.saturating_add(t.sampled_seconds));
                (None, gaps.longest(), capacity.report(&roster, sampled, now))
            }
            Subject::Node { timeouts, .. } => (timeouts.map(|t| t.longest), None, None),
        };
        if let Some(gaps) = &longest_gaps {
            tracing::debug!(
                event = "monitor_collection_gaps",
                first = range.first(now),
                width,
                now,
                unknown = ?gaps.unknown,
                lost = ?gaps.lost,
            );
        }
        Ok(Report {
            periods,
            capacity,
            longest_timeout,
            longest_gaps,
        })
    }

    fn read_period(
        &self,
        store: &impl Store,
        roster: &Roster,
        window: Window,
        subject: &mut Subject<'_>,
    ) -> Result<Period> {
        let (prefix, _, _) = window.range.layout();
        let node = subject.key();
        let mut totals = read_totals(store, &record_key(prefix, window.start, node))?;
        let mut collection = if node.is_some() {
            read_totals(store, &record_key(prefix, window.start, None))?.collection
        } else {
            std::mem::take(&mut totals.collection)
        };
        self.extend_collection(&mut collection, roster, window.start, window.closed_end());
        Ok(self.period(roster, window, subject, totals, &collection))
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
        let window = Window { start, range, now };
        let roster = self.roster(store)?;
        let scope = format!("{}/", bucket_key(prefix, start));
        // Historical membership includes retired relays and nodes whose first
        // observation has not been flushed. Today's roster describes neither.
        let mut nodes = BTreeMap::new();
        let mut collection = Collection::default();
        for (id, _, _, _) in roster.during(None, start, window.end()) {
            nodes.entry(*id).or_default();
        }
        for (id, raw) in store.scan(&scope, None)? {
            let Some(suffix) = id.strip_prefix(&scope) else {
                continue;
            };
            if suffix == FLEET {
                collection = decode_totals(&id, &raw).collection;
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
        self.extend_collection(&mut collection, &roster, start, window.closed_end());
        for (node, totals) in nodes {
            let period = self.period(
                &roster,
                window,
                &mut Subject::node(&node),
                totals,
                &collection,
            );
            if period.relay.is_some() || period.coverage.is_some() {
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
        roster: &Roster,
        window: Window,
        subject: &mut Subject<'_>,
        mut totals: Totals,
        collection: &Collection,
    ) -> Period {
        let node = subject.key();
        // The open minute contributes values but cannot cover an earlier gap.
        // Delayed flushes for closed minutes still count on both sides.
        for (&at, minute) in self.pending.range(window.minutes()) {
            let closed = (self.clock.since..window.closed_end())
                .contains(&at)
                .then_some(roster);
            minute.project(window.range, node, at, closed, &mut totals);
        }
        if let Subject::Fleet { capacity, .. } = subject {
            capacity.merge(std::mem::take(&mut totals.capacity));
        }
        let coverage =
            std::mem::take(&mut totals.receipts).report(roster, subject, window, collection);
        let api_coverage = node.is_none().then(|| {
            let mut expected = Minutes::default();
            expected.include(window.start, window.closed_end());
            collection.report(&expected)
        });
        Period::new(window.start, coverage, api_coverage, totals)
    }
}

#[derive(Serialize)]
pub struct Report {
    pub periods: Vec<Period>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub capacity: Option<capacity::Summary>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub longest_timeout: Option<Interval>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub longest_gaps: Option<LongestGaps>,
}

#[derive(Serialize)]
pub struct Period {
    pub start: u64,
    pub coverage: Option<Coverage>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub api_coverage: Option<CollectionMinutes>,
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
        api_coverage: Option<CollectionMinutes>,
        totals: Totals,
    ) -> Self {
        let observed = api_coverage
            .as_ref()
            .is_some_and(|minutes| minutes.collected > 0);
        Self {
            start,
            coverage,
            api_coverage,
            api: totals.api.report(observed),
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
