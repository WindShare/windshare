#[path = "relay_history.rs"]
mod relay_history;

use super::{
    FleetMinute, Outcome,
    api::{Breakdown, Counts, SERVICES, ServiceReport},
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

#[derive(Clone, Copy, Default, Debug, PartialEq, Eq, Serialize)]
struct Minute {
    first_second: u64,
    last_second: u64,
    #[serde(skip_serializing_if = "Option::is_none")]
    relay: Option<FleetMinute>,
    requests: u32,
    server_errors: u32,
    rate_limited: u32,
    accounts_created: u32,
}

impl Bucket {
    fn accumulate_into(&self, minute: &mut Minute, services: &mut [ServiceReport<Counts>]) {
        minute.accounts_created = minute
            .accounts_created
            .saturating_add(self.api.accounts_created);
        for row in services {
            let counts = self.api.counts(row.service);
            if counts.requests == 0 {
                continue;
            }
            row.counts.add(counts);
            minute.requests = minute.requests.saturating_add(counts.requests);
            minute.server_errors = minute.server_errors.saturating_add(counts.server_errors);
            minute.rate_limited = minute.rate_limited.saturating_add(counts.rate_limited);
        }
    }
}

#[derive(Serialize)]
pub struct Report {
    sampled_at: u64,
    window_seconds: usize,
    covered_seconds: u64,
    accounts_created: u32,
    total: Counts,
    services: [ServiceReport<Counts>; SERVICES.len()],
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

    pub fn report(&self, now: u64) -> Report {
        let mut report = Report {
            sampled_at: now,
            window_seconds: WINDOW_SECONDS,
            covered_seconds: now
                .saturating_sub(self.started_at)
                .min(WINDOW_SECONDS as u64),
            accounts_created: 0,
            total: Counts::default(),
            services: SERVICES.map(|service| ServiceReport {
                service,
                counts: Counts::default(),
            }),
            minutes: [None; WINDOW_MINUTES],
        };
        // Anchoring to the sample keeps each bar aligned with the rolling totals.
        // Both endpoints count: a request can complete in the startup second.
        let ages = (0..=report.covered_seconds).step_by(SECONDS_PER_MINUTE);
        for (slot, age) in report.minutes.iter_mut().rev().zip(ages) {
            let last_second = now - age;
            let first_second = last_second
                .saturating_sub(SECONDS_PER_MINUTE as u64 - 1)
                .max(now - report.covered_seconds);
            let mut minute = Minute {
                first_second,
                last_second,
                ..Minute::default()
            };
            for second in first_second..=last_second {
                let bucket = &self.buckets[bucket_index(second)];
                if bucket.second == second {
                    bucket.accumulate_into(&mut minute, &mut report.services);
                }
            }
            report.accounts_created = report
                .accounts_created
                .saturating_add(minute.accounts_created);
            *slot = Some(minute);
        }
        self.relays.summarize(&mut report.minutes);
        for row in &report.services {
            report.total.add(row.counts);
        }
        report
    }
}

#[cfg(test)]
#[path = "activity_tests.rs"]
mod tests;
