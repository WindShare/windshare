use super::{
    FleetMinute, History, MINUTE, Minute, Operation,
    api::{Breakdown, Counts, SERVICES, Service, ServiceReport},
};
use crate::Store;
use serde::{Deserialize, Serialize};
use std::collections::BTreeMap;

const WINDOW: usize = 15;
pub(super) type Failures = BTreeMap<Operation, Failure>;

#[derive(Default, Clone, Copy, Serialize, Deserialize)]
pub(super) struct Failure {
    at: u64,
    count: u32,
}

impl Failure {
    pub fn record(&mut self, at: u64) {
        self.at = self.at.max(at);
        self.count = self.count.saturating_add(1);
    }
}

#[derive(Default, Serialize, Deserialize)]
pub(super) struct Live {
    pub start: u64,
    relay: Option<FleetMinute>,
    api: Breakdown,
    errors: Failures,
    // Only the preceding slot can establish continuity across hibernation.
    pub latest: BTreeMap<String, u64>,
}

pub(super) fn key(start: u64) -> String {
    format!("monitor/live/{:02}", start / MINUTE % WINDOW as u64)
}

impl Live {
    pub fn sample(start: u64, minute: &Minute) -> Self {
        Self {
            start,
            relay: minute.fleet(),
            api: minute.api.clone(),
            errors: minute.errors.clone(),
            latest: BTreeMap::new(),
        }
    }

    pub fn read(store: &impl Store, start: u64) -> Option<Self> {
        let key = key(start);
        match crate::store::load::<Self>(store, &key) {
            Ok(value) => value.filter(|sample| sample.start == start),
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
    // UTC minute keys stay stable while polling. A missing or recycled slot
    // is unknown, never an assertion that the service received no traffic.
    pub fn activity(&self, store: &impl Store, now: u64) -> Report {
        let mut api = Breakdown::default();
        let mut errors = Failures::new();
        let minutes = std::array::from_fn(|index| {
            let first_second = (now / MINUTE).checked_sub((WINDOW - 1 - index) as u64)? * MINUTE;
            let last_second = now.min(first_second + MINUTE - 1);
            let slot = self
                .pending
                .get(&first_second)
                .map(|minute| Live::sample(first_second, minute))
                .or_else(|| Live::read(store, first_second))?;
            api.add(&slot.api);
            for (operation, error) in slot.errors {
                let total = errors.entry(operation).or_default();
                total.at = error.at;
                total.count = total.count.saturating_add(error.count);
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
        let last_errors = errors
            .into_iter()
            .map(|(op, failure)| LastError {
                operation: op.name(),
                service: op.service(),
                failure,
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
