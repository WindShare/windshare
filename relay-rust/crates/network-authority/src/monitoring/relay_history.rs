use super::{Minute, WINDOW_SECONDS};
use crate::{RelaySample, fleet::topology::MAX_NODES, monitoring::RelayWindow};
use hashlink::LruCache;
use std::collections::VecDeque;

struct Point {
    reported_at: u64,
    relay: RelayWindow,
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
        let point = Point {
            reported_at: sample.reported_at,
            relay: sample.into(),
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
        // Sampling has already excluded overlapping intervals. In a burst
        // only the first receipt in a second can carry a valid delta.
        if let Some(last) = points.back_mut()
            && point.reported_at == last.reported_at
        {
            last.relay.append(point.relay);
            return;
        }
        points.push_back(point);
    }

    pub(super) fn summarize(&self, minutes: &mut [Option<Minute>]) {
        for (_, points) in &self.0 {
            let mut samples = points.iter().peekable();
            for minute in minutes.iter_mut().flatten() {
                let mut relay = None;
                while let Some(point) = samples.next_if(|p| p.reported_at <= minute.last_second) {
                    if point.reported_at >= minute.first_second {
                        relay
                            .get_or_insert_with(RelayWindow::default)
                            .append(point.relay);
                    }
                }
                if let Some(window) = relay {
                    minute.relay.get_or_insert_default().add_relay(window);
                }
            }
        }
    }
}
