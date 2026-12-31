#[path = "relay_history.rs"]
mod relay_history;

use super::{
    FleetMinute, Operation, Outcome,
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

#[derive(Clone, Copy, Serialize)]
struct LastError {
    operation: &'static str,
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
    // A failure and all subsequent successes expire in that order. Only
    // the latest failure per operation needs a slot outside the service ring.
    last_errors: [Option<LastError>; Operation::COUNT],
    relays: RelayHistory,
}

impl Activity {
    pub fn new(now: u64) -> Self {
        Self {
            started_at: now,
            buckets: vec![Bucket::default(); WINDOW_SECONDS].into_boxed_slice(),
            last_errors: [None; Operation::COUNT],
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
        self.record_recovery(now, &outcome);
        if let Outcome::RelayStatus(crate::RelayReceipt::Sample(sample)) = outcome {
            self.relays.record(sample);
        }
    }

    fn record_recovery(&mut self, now: u64, outcome: &Outcome) {
        let operation = outcome.operation();
        let slot = &mut self.last_errors[operation as usize];
        if outcome.is_server_error() {
            *slot = Some(LastError {
                operation: operation.name(),
                service: operation.service(),
                at: now,
                subsequent_successes: 0,
            });
        } else if let Some(error) = slot
            && now > error.at
        {
            // Requests completing in the same second have no reliable order.
            if now - error.at >= WINDOW_SECONDS as u64 {
                *slot = None;
            } else if outcome.is_success() {
                error.subsequent_successes = error.subsequent_successes.saturating_add(1);
            }
        }
    }

    fn samples(&self, first: u64, last: u64) -> impl Iterator<Item = &Bucket> {
        (first..=last).filter_map(|second| {
            let bucket = &self.buckets[bucket_index(second)];
            (bucket.second == second).then_some(bucket)
        })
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
        let seconds = now.saturating_sub(WINDOW_SECONDS as u64 - 1)..=now;
        let last_errors = self
            .last_errors
            .iter()
            .flatten()
            .filter(|error| seconds.contains(&error.at))
            .copied()
            .collect();
        Report {
            sampled_at: now,
            window_seconds: WINDOW_SECONDS,
            covered_seconds,
            accounts_created: window.accounts_created,
            total: window.total(),
            services: window.rows(),
            last_errors,
            minutes,
        }
    }
}

#[cfg(test)]
#[path = "activity_tests.rs"]
mod tests;
