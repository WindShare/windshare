#[path = "relay_history.rs"]
mod relay_history;

use relay_history::{RelayHistory, RelayMinute};
use serde::Serialize;

const WINDOW_MINUTES: usize = 15;
const SECONDS_PER_MINUTE: usize = 60;
const WINDOW_SECONDS: usize = WINDOW_MINUTES * SECONDS_PER_MINUTE;

fn bucket_index(second: u64) -> usize {
    usize::try_from(second % WINDOW_SECONDS as u64).expect("bounded second index")
}

#[derive(Clone, Copy, Debug, Eq, PartialEq, Serialize)]
#[serde(rename_all = "snake_case")]
pub enum Service {
    Registration,
    Login,
    Tickets,
    Accounts,
    Devices,
    Nodes,
}

const SERVICES: [Service; 6] = [
    Service::Registration,
    Service::Login,
    Service::Tickets,
    Service::Accounts,
    Service::Devices,
    Service::Nodes,
];

#[derive(Clone, Copy)]
pub enum Outcome {
    AccountCreated,
    RelayStatus(crate::RelaySample),
    Response(u16),
    HandlerError,
}

#[derive(Clone, Copy, Default, Debug, PartialEq, Eq, Serialize)]
struct Counts {
    requests: u32,
    server_errors: u32,
    rate_limited: u32,
    challenges: u32,
    other_4xx: u32,
}

impl Counts {
    const fn add(&mut self, other: Self) {
        self.requests = self.requests.saturating_add(other.requests);
        self.server_errors = self.server_errors.saturating_add(other.server_errors);
        self.rate_limited = self.rate_limited.saturating_add(other.rate_limited);
        self.challenges = self.challenges.saturating_add(other.challenges);
        self.other_4xx = self.other_4xx.saturating_add(other.other_4xx);
    }
}

#[derive(Clone, Default)]
struct Bucket {
    second: u64,
    services: [Counts; SERVICES.len()],
    accounts_created: u32,
}

#[derive(Serialize)]
struct ServiceReport {
    service: Service,
    #[serde(flatten)]
    counts: Counts,
}

#[derive(Clone, Copy, Default, Debug, PartialEq, Eq, Serialize)]
struct Minute {
    first_second: u64,
    last_second: u64,
    #[serde(skip_serializing_if = "Option::is_none")]
    relay: Option<RelayMinute>,
    requests: u32,
    server_errors: u32,
    rate_limited: u32,
    accounts_created: u32,
}

impl Bucket {
    fn accumulate_into(&self, minute: &mut Minute, services: &mut [ServiceReport]) {
        minute.accounts_created = minute
            .accounts_created
            .saturating_add(self.accounts_created);
        for row in services {
            let counts = self.services[row.service as usize];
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
    services: [ServiceReport; SERVICES.len()],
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

    pub fn record(&mut self, now: u64, service: Service, outcome: Outcome) {
        let bucket = &mut self.buckets[bucket_index(now)];
        if bucket.second != now {
            *bucket = Bucket {
                second: now,
                ..Bucket::default()
            };
        }
        let counts = &mut bucket.services[service as usize];
        counts.requests = counts.requests.saturating_add(1);
        let counter = match outcome {
            Outcome::AccountCreated => &mut bucket.accounts_created,
            Outcome::RelayStatus(sample) => {
                self.relays.record(sample);
                return;
            }
            Outcome::Response(429) => &mut counts.rate_limited,
            Outcome::Response(428) => &mut counts.challenges,
            Outcome::Response(400..=499) => &mut counts.other_4xx,
            Outcome::Response(500..=599) | Outcome::HandlerError => &mut counts.server_errors,
            Outcome::Response(_) => return,
        };
        *counter = counter.saturating_add(1);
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
