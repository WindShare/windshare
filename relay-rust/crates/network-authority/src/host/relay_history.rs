use super::{Minute, WINDOW_SECONDS};
use crate::{RelaySample, fleet::topology::MAX_NODES};
use hashlink::LruCache;
use serde::Serialize;
use std::collections::VecDeque;

#[derive(Clone, Copy, Debug, Default, PartialEq, Eq, Serialize)]
pub(super) struct RelayMinute {
    pub reporting_relays: usize,
    pub active_sessions: u64,
    pub intervals: Option<IntervalTotals>,
}

#[derive(Clone, Copy, Debug, Default, PartialEq, Eq, Serialize)]
pub(super) struct IntervalTotals {
    pub sampled_relays: usize,
    pub egress_bps: u64,
    pub admission_refusals: u64,
}

struct Point {
    created_at: u64,
    reported_at: u64,
    sessions: u64,
    interval: Option<Traffic>,
}

// The rolling fleet chart needs only the totals. Keep per-node diagnostics
// out of the history, which can hold one point per node per second.
struct Traffic {
    average_egress_bps: u64,
    admission_refusals: u64,
}

// Keep receipt times until a read anchors the rolling minutes. Fixed wall-clock
// buckets would split the console's most recent 60 seconds across two bars.
pub(super) struct RelayHistory(LruCache<[u8; 32], VecDeque<Point>>);

impl RelayHistory {
    pub(super) fn new() -> Self {
        // Enrollment churn must not leave an unbounded set of retired keys.
        Self(LruCache::new(MAX_NODES))
    }

    pub(super) fn record(&mut self, sample: RelaySample) {
        let mut point = Point {
            created_at: sample.created_at,
            reported_at: sample.reported_at,
            sessions: sample.active_sessions,
            interval: sample.interval.map(|i| Traffic {
                average_egress_bps: i.average_egress_bps,
                admission_refusals: i.admission_refusals,
            }),
        };
        let Some(points) = self.0.get_mut(&sample.node) else {
            self.0.insert(sample.node, VecDeque::from([point]));
            return;
        };

        while points.front().is_some_and(|p| {
            sample.reported_at.saturating_sub(p.reported_at) >= WINDOW_SECONDS as u64
        }) {
            points.pop_front();
        }
        if let Some(last) = points.back_mut() {
            if point.reported_at < last.reported_at || point.created_at <= last.created_at {
                tracing::debug!(event = "relay_sample_out_of_order", node = ?sample.node,
                    created_at = point.created_at, reported_at = point.reported_at,
                    last_created_at = last.created_at);
                return;
            }
            // A late retry can replace the stored baseline. Never count a
            // subsequent delta that overlaps an already observed interval.
            if sample
                .interval
                .is_some_and(|i| point.created_at - last.created_at < i.seconds)
            {
                tracing::debug!(event = "relay_interval_overlap", node = ?sample.node,
                    created_at = point.created_at, last_created_at = last.created_at);
                point.interval = None;
            }
            // At most one point per receipt second, including retry bursts.
            if point.reported_at == last.reported_at {
                last.created_at = point.created_at;
                last.sessions = point.sessions;
                return;
            }
        }
        points.push_back(point);
    }

    pub(super) fn summarize(&self, minutes: &mut [Option<Minute>]) {
        for (_, points) in &self.0 {
            let mut samples = points.iter().peekable();
            for minute in minutes.iter_mut().flatten() {
                let mut sessions = None;
                let mut egress = None;
                let mut refusals = 0_u64;
                while let Some(point) = samples.next_if(|p| p.reported_at <= minute.last_second) {
                    if point.reported_at < minute.first_second {
                        continue;
                    }
                    // Gauges contribute once per relay. Each valid refusal
                    // delta belongs only to the minute in which it arrived.
                    sessions = Some(point.sessions);
                    if let Some(interval) = &point.interval {
                        egress = Some(interval.average_egress_bps);
                        refusals = refusals.saturating_add(interval.admission_refusals);
                    }
                }
                if let Some(count) = sessions {
                    let total = minute.relay.get_or_insert_default();
                    total.reporting_relays += 1;
                    total.active_sessions = total.active_sessions.saturating_add(count);
                    if let Some(bps) = egress {
                        let rates = total.intervals.get_or_insert_default();
                        rates.sampled_relays += 1;
                        rates.egress_bps = rates.egress_bps.saturating_add(bps);
                        rates.admission_refusals =
                            rates.admission_refusals.saturating_add(refusals);
                    }
                }
            }
        }
    }
}
