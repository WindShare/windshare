use crate::RelayReceipt;
use serde::{Deserialize, Serialize};
use std::collections::BTreeMap;

#[derive(Clone, Copy, Debug, Eq, PartialEq, Ord, PartialOrd, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum Service {
    Registration,
    Login,
    Tickets,
    Accounts,
    Devices,
    Nodes,
}

pub(super) const SERVICES: [Service; 6] = [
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
    RelayStatus(RelayReceipt),
    Response(Service, u16),
    HandlerError(Service),
}

impl From<crate::RelaySample> for Outcome {
    fn from(sample: crate::RelaySample) -> Self {
        Self::RelayStatus(RelayReceipt::Sample(sample))
    }
}

#[derive(Clone, Copy, Default, Debug, PartialEq, Eq, Serialize)]
pub(super) struct Counts {
    pub requests: u32,
    pub server_errors: u32,
    pub rate_limited: u32,
    pub challenges: u32,
    pub other_4xx: u32,
}

impl Counts {
    pub fn successes(self) -> u32 {
        self.requests
            .saturating_sub(self.server_errors)
            .saturating_sub(self.rate_limited)
            .saturating_sub(self.challenges)
            .saturating_sub(self.other_4xx)
    }

    pub fn add(&mut self, other: Self) {
        self.requests = self.requests.saturating_add(other.requests);
        self.server_errors = self.server_errors.saturating_add(other.server_errors);
        self.rate_limited = self.rate_limited.saturating_add(other.rate_limited);
        self.challenges = self.challenges.saturating_add(other.challenges);
        self.other_4xx = self.other_4xx.saturating_add(other.other_4xx);
    }
}

// Both windows use fixed slots on the request path. Only the minute flush
// and console reads need sparse, named rows or day-sized counters.
#[derive(Clone, Default)]
pub(super) struct Breakdown {
    services: [Counts; SERVICES.len()],
    pub accounts_created: u32,
}

impl Breakdown {
    pub fn add(&mut self, other: &Self) {
        self.accounts_created = self.accounts_created.saturating_add(other.accounts_created);
        for (sum, counts) in self.services.iter_mut().zip(&other.services) {
            if counts.requests > 0 {
                sum.add(*counts);
            }
        }
    }

    pub fn total(&self) -> Counts {
        let mut total = Counts::default();
        for counts in self.services {
            total.add(counts);
        }
        total
    }

    pub fn rows(&self) -> [ServiceReport<Counts>; SERVICES.len()] {
        SERVICES.map(|service| ServiceReport {
            service,
            counts: self.counts(service),
        })
    }

    pub fn counts(&self, service: Service) -> Counts {
        self.services[service as usize]
    }

    pub fn record(&mut self, outcome: Outcome) {
        let service = match outcome {
            Outcome::AccountCreated => Service::Registration,
            Outcome::RelayStatus(_) => Service::Nodes,
            Outcome::Response(service, _) | Outcome::HandlerError(service) => service,
        };
        let counts = &mut self.services[service as usize];
        counts.requests = counts.requests.saturating_add(1);
        let counter = match outcome {
            Outcome::AccountCreated => &mut self.accounts_created,
            Outcome::Response(_, 429) => &mut counts.rate_limited,
            Outcome::Response(_, 428) => &mut counts.challenges,
            Outcome::Response(_, 400..=499) => &mut counts.other_4xx,
            Outcome::Response(_, 500..=599) | Outcome::HandlerError(_) => &mut counts.server_errors,
            Outcome::Response(..) | Outcome::RelayStatus(_) => return,
        };
        *counter = counter.saturating_add(1);
    }
}

#[derive(Debug, PartialEq, Eq, Serialize)]
pub struct ServiceReport<T> {
    pub service: Service,
    #[serde(flatten)]
    pub counts: T,
}

#[derive(Default, Copy, Clone, Serialize, Deserialize)]
pub struct RequestTotals {
    pub requests: u64,
    pub server_errors: u64,
    pub rate_limited: u64,
}

impl RequestTotals {
    fn add(&mut self, other: Self) {
        self.requests = self.requests.saturating_add(other.requests);
        self.server_errors = self.server_errors.saturating_add(other.server_errors);
        self.rate_limited = self.rate_limited.saturating_add(other.rate_limited);
    }
}

#[derive(Default, Serialize, Deserialize)]
pub(super) struct ApiRollup {
    accounts_created: u64,
    #[serde(default, skip_serializing_if = "BTreeMap::is_empty")]
    services: BTreeMap<Service, RequestTotals>,
    // Pre-upgrade totals have no attribution. Keep them separate even when
    // a deployment splits an hour or day, and derive the sum only on read.
    #[serde(flatten)]
    unclassified: Option<RequestTotals>,
}

#[derive(Serialize)]
pub struct ApiReport {
    #[serde(flatten)]
    pub total: RequestTotals,
    pub accounts_created: u64,
    pub services: Vec<ServiceReport<RequestTotals>>,
    pub unclassified: Option<RequestTotals>,
}

impl ApiRollup {
    pub fn add(&mut self, minute: &Breakdown) {
        self.accounts_created = self
            .accounts_created
            .saturating_add(u64::from(minute.accounts_created));
        for service in SERVICES {
            let counts = minute.counts(service);
            if counts.requests > 0 {
                self.services
                    .entry(service)
                    .or_default()
                    .add(RequestTotals {
                        requests: counts.requests.into(),
                        server_errors: counts.server_errors.into(),
                        rate_limited: counts.rate_limited.into(),
                    });
            }
        }
    }

    pub fn report(self, observed: bool) -> Option<ApiReport> {
        let unclassified = self.unclassified.filter(|counts| counts.requests > 0);
        if !observed && self.services.is_empty() && unclassified.is_none() {
            return None;
        }
        let mut total = unclassified.unwrap_or_default();
        let mut services = Vec::with_capacity(self.services.len());
        for (service, counts) in self.services {
            total.add(counts);
            services.push(ServiceReport { service, counts });
        }
        Some(ApiReport {
            total,
            accounts_created: self.accounts_created,
            services,
            unclassified,
        })
    }
}
