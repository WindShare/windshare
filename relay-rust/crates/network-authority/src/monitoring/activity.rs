#[path = "relay_history.rs"]
mod relay_history;

use super::{
    FleetMinute, Outcome,
    api::{Breakdown, Counts, SERVICES, Service, ServiceReport},
};
use relay_history::RelayHistory;
use serde::Serialize;

const WINDOW_MINUTES: usize = 15;
const SECONDS_PER_MINUTE: usize = 60;
const WINDOW_SECONDS: usize = WINDOW_MINUTES * SECONDS_PER_MINUTE;

fn bucket_index(second: u64) -> usize {
    usize::try_from(second % WINDOW_SECONDS as u64).expect("bounded second index")
}

#[derive(Clone, Default)]
struct Bucket {
    second: u64,
    api: Breakdown,
}

#[derive(Default, Debug, PartialEq, Eq, Serialize)]
struct Minute {
    first_second: u64,
    last_second: u64,
    #[serde(skip_serializing_if = "Option::is_none")]
    relay: Option<FleetMinute>,
    #[serde(flatten)]
    total: Counts,
    accounts_created: u32,
    services: Vec<ServiceReport<Counts>>,
}

#[derive(Serialize)]
struct LastError {
    service: Service,
    at: u64,
    subsequent_successes: u32,
}

#[derive(Serialize)]
pub struct Report {
    sampled_at: u64,
    window_seconds: usize,
    covered_seconds: u64,
    accounts_created: u32,
    total: Counts,
    services: [ServiceReport<Counts>; SERVICES.len()],
    last_errors: Vec<LastError>,
    // Oldest first. None is outside this instance's lifetime, distinct from an idle minute.
    minutes: [Option<Minute>; WINDOW_MINUTES],
}

/// One ring per authority instance. Timestamped slots expire without timers,
/// writes to storage, or a sweep after a long idle period.
pub struct Activity {
    started_at: u64,
    buckets: Box<[Bucket]>,
    relays: RelayHistory,
}

impl Activity {
    pub fn new(now: u64) -> Self {
        Self {
            started_at: now,
            buckets: vec![Bucket::default(); WINDOW_SECONDS].into_boxed_slice(),
            relays: RelayHistory::new(),
        }
    }

    pub fn record(&mut self, now: u64, outcome: Outcome) {
        let bucket = &mut self.buckets[bucket_index(now)];
        if bucket.second != now {
            *bucket = Bucket {
                second: now,
                ..Bucket::default()
            };
        }
        bucket.api.record(outcome);
        if let Outcome::RelayStatus(crate::RelayReceipt::Sample(sample)) = outcome {
            self.relays.record(sample);
        }
    }

    fn samples(&self, first: u64, last: u64) -> impl DoubleEndedIterator<Item = &Bucket> {
        (first..=last).filter_map(|second| {
            let bucket = &self.buckets[bucket_index(second)];
            (bucket.second == second).then_some(bucket)
        })
    }

    fn last_error(&self, service: Service, minutes: &[Option<Minute>]) -> Option<LastError> {
        let mut later = Counts::default();
        for minute in minutes.iter().rev().flatten() {
            let Some(row) = minute.services.iter().find(|row| row.service == service) else {
                continue;
            };
            if row.counts.server_errors == 0 {
                later.add(row.counts);
                continue;
            }
            // Only the last failing minute needs a second look. Its boundaries
            // shift on every poll and ties within a second are unordered.
            for bucket in self.samples(minute.first_second, minute.last_second).rev() {
                let counts = bucket.api.counts(service);
                if counts.server_errors > 0 {
                    return Some(LastError {
                        service,
                        at: bucket.second,
                        subsequent_successes: later.successes(),
                    });
                }
                later.add(counts);
            }
        }
        None
    }

    pub fn report(&self, now: u64) -> Report {
        let covered_seconds = now
            .saturating_sub(self.started_at)
            .min(WINDOW_SECONDS as u64);
        let mut window = Breakdown::default();
        let mut minutes = [const { None }; WINDOW_MINUTES];
        // Anchoring to the sample keeps each bar aligned with the rolling totals.
        // Both endpoints count: a request can complete in the startup second.
        let ages = (0..=covered_seconds).step_by(SECONDS_PER_MINUTE);
        for (slot, age) in minutes.iter_mut().rev().zip(ages) {
            let last_second = now - age;
            let first_second = last_second
                .saturating_sub(SECONDS_PER_MINUTE as u64 - 1)
                .max(now - covered_seconds);
            let mut minute = Breakdown::default();
            for bucket in self.samples(first_second, last_second) {
                minute.add(&bucket.api);
            }
            window.add(&minute);
            *slot = Some(Minute {
                first_second,
                last_second,
                relay: None,
                total: minute.total(),
                accounts_created: minute.accounts_created,
                // Idle minutes still carry an empty list, distinct from a pre-start slot.
                services: minute
                    .rows()
                    .into_iter()
                    .filter(|row| row.counts.requests > 0)
                    .collect(),
            });
        }
        self.relays.summarize(&mut minutes);
        let services = window.rows();
        let last_errors = services
            .iter()
            .filter(|row| row.counts.server_errors > 0)
            .filter_map(|row| self.last_error(row.service, &minutes))
            .collect();
        Report {
            sampled_at: now,
            window_seconds: WINDOW_SECONDS,
            covered_seconds,
            accounts_created: window.accounts_created,
            total: window.total(),
            services,
            last_errors,
            minutes,
        }
    }
}

#[cfg(test)]
#[path = "activity_tests.rs"]
mod tests;
