use super::{
    FleetMinute, History, MINUTE, Minute, Operation, Outcome,
    api::{Breakdown, Counts, SERVICES, Service, ServiceReport},
};
use crate::Store;
use serde::{Deserialize, Serialize};
use std::collections::BTreeMap;

const WINDOW: usize = 15;
const PREFIX: &str = "monitor/live/";

#[derive(Clone, Copy, Serialize, Deserialize)]
struct Failure {
    at: u64,
    count: u32,
    subsequent_successes: u32,
}

// A success-only minute can confirm progress for a failure in an older
// slot. A new failure supersedes that evidence but keeps the error total.
#[derive(Clone, Copy, Serialize, Deserialize)]
enum Evidence {
    Successes(u32),
    Failed(Failure),
}

#[derive(Default, Clone, Serialize, Deserialize)]
pub(super) struct Operations(BTreeMap<Operation, Evidence>);

impl Operations {
    pub fn record(&mut self, at: u64, outcome: Outcome) {
        let op = outcome.operation();
        if outcome.is_server_error() {
            self.append(
                op,
                Evidence::Failed(Failure {
                    at,
                    count: 1,
                    subsequent_successes: 0,
                }),
            );
        } else if outcome.is_success() {
            // Second-resolution receipts do not establish order within a second.
            if matches!(self.0.get(&op), Some(Evidence::Failed(last)) if last.at >= at) {
                return;
            }
            self.append(op, Evidence::Successes(1));
        }
    }

    fn append(&mut self, op: Operation, later: Evidence) {
        let current = self.0.entry(op).or_insert(Evidence::Successes(0));
        match later {
            Evidence::Successes(count) => {
                let successes = match current {
                    Evidence::Successes(n) => n,
                    Evidence::Failed(last) => &mut last.subsequent_successes,
                };
                *successes = successes.saturating_add(count);
            }
            Evidence::Failed(mut failure) => {
                if let Evidence::Failed(old) = current {
                    failure.count = failure.count.saturating_add(old.count);
                }
                *current = Evidence::Failed(failure);
            }
        }
    }
}

#[derive(Default, Serialize, Deserialize)]
pub(super) struct Live {
    pub start: u64,
    relay: Option<FleetMinute>,
    api: Breakdown,
    operations: Operations,
}

pub(super) fn key(start: u64) -> String {
    format!("{PREFIX}{:02}", start / MINUTE % WINDOW as u64)
}

impl Live {
    pub fn sample(start: u64, minute: &Minute) -> Self {
        Self {
            start,
            relay: minute.fleet(),
            api: minute.api.clone(),
            operations: minute.operations.clone(),
        }
    }

    fn decode(raw: &str, start: u64) -> Option<Self> {
        match serde_json::from_str::<Self>(raw) {
            Ok(sample) => (sample.start == start).then_some(sample),
            Err(error) => {
                tracing::warn!(event="monitor_live_unavailable",start,%error);
                None
            }
        }
    }
}

#[derive(Serialize)]
struct Point {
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
    operation: &'static str,
    service: Service,
    #[serde(flatten)]
    failure: Failure,
}

#[derive(Serialize)]
pub struct Report {
    sampled_at: u64,
    window_seconds: u64,
    accounts_created: u32,
    total: Counts,
    services: [ServiceReport<Counts>; SERVICES.len()],
    last_errors: Vec<LastError>,
    minutes: [Option<Point>; WINDOW],
}

impl History {
    pub fn activity(&self, store: &impl Store, now: u64) -> Report {
        // Slot order wraps. Replay in UTC order so only later successes can
        // confirm recovery, and never reuse an older minute in the same slot.
        let mut slots: BTreeMap<_, _> = match store.scan(PREFIX, Some(WINDOW)) {
            Ok(rows) => rows.into_iter().collect(),
            Err(error) => {
                tracing::warn!(event="monitor_live_window_unavailable",now,%error);
                BTreeMap::new()
            }
        };
        let mut api = Breakdown::default();
        let mut operations = Operations::default();
        let minutes = std::array::from_fn(|index| {
            let first_second = (now / MINUTE).checked_sub((WINDOW - 1 - index) as u64)? * MINUTE;
            let last_second = now.min(first_second + MINUTE - 1);
            let slot = self
                .pending
                .get(&first_second)
                .map(|minute| Live::sample(first_second, minute))
                .or_else(|| Live::decode(&slots.remove(&key(first_second))?, first_second))?;
            api.add(&slot.api);
            for (operation, evidence) in slot.operations.0 {
                operations.append(operation, evidence);
            }
            Some(Point {
                first_second,
                last_second,
                relay: slot.relay,
                total: slot.api.total(),
                accounts_created: slot.api.accounts_created,
                services: slot
                    .api
                    .rows()
                    .into_iter()
                    .filter(|row| row.counts.requests > 0)
                    .collect(),
            })
        });
        let last_errors = operations
            .0
            .into_iter()
            .filter_map(|(op, evidence)| {
                let Evidence::Failed(failure) = evidence else {
                    return None;
                };
                Some(LastError {
                    operation: op.name(),
                    service: op.service(),
                    failure,
                })
            })
            .collect();
        Report {
            sampled_at: now,
            window_seconds: WINDOW as u64 * MINUTE,
            accounts_created: api.accounts_created,
            total: api.total(),
            services: api.rows(),
            last_errors,
            minutes,
        }
    }
}
