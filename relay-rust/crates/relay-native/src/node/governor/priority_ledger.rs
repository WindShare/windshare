//! One local debit per account and UTC day. Dispatch identifies which debits
//! a receipt can settle, without changing the scheduling estimate.
use super::{PrioritySpan, SchedulingDecision};
use crate::node::access::SchedulingPolicy;
use std::collections::BTreeMap;
use windshare_relay_access::{
    AccountId, Issuer,
    entitlement::{Allowance, DAY_SECONDS},
    usage::{DAY_MILLIS, MILLIS_PER_SECOND, UsageRecord},
};

#[path = "service_coverage.rs"]
mod service_coverage;
use service_coverage::Coverage;

type AccountDay = (AccountId, u64);

#[derive(Default)]
struct Estimate {
    version: u64,
    authority_ms: u64,
    unsettled_ms: u64,
    reserved_ms: u64,
    coverage: Coverage,
}

impl Estimate {
    fn refresh(&mut self, version: u64, remaining_seconds: u64) {
        let remaining_ms = remaining_seconds.saturating_mul(MILLIS_PER_SECOND);
        // A peer can report the same service before our batch leaves the node.
        // Each decrease can offset only the reservation already held at refresh.
        let decrease_ms = self.authority_ms.saturating_sub(remaining_ms);
        self.reserved_ms = self
            .reserved_ms
            .saturating_sub(decrease_ms)
            .min(self.unsettled_ms);
        self.authority_ms = remaining_ms;
        self.version = version;
    }

    const fn exhausted(&self) -> bool {
        self.reserved_ms >= self.authority_ms
    }

    const fn debit(&mut self, duration_ms: u64) {
        self.unsettled_ms += duration_ms;
        self.reserved_ms += duration_ms;
    }

    const fn settle(&mut self, duration_ms: u64) {
        // Retire the exact batch now, but clamp the reservation only alongside
        // the next balance. Subtracting both a receipt and its balance drop
        // would spend the same credit twice and forgive service earned in flight.
        self.unsettled_ms -= duration_ms;
    }
}

#[derive(Default)]
pub(super) struct Dispatch {
    slot: i64,
    seq: u64,
    durations_ms: BTreeMap<AccountDay, u64>,
}

impl Dispatch {
    pub(super) fn from_records(slot: i64, seq: u64, records: &[UsageRecord]) -> Self {
        let mut batch = Self {
            slot,
            seq,
            ..Self::default()
        };
        // Split records belong to the same durable slot. Sum their canonical
        // spans before taking the lock shared with frame scheduling.
        for record in records.iter().filter(|r| !r.priority_intervals.is_empty()) {
            *batch
                .durations_ms
                .entry((record.account, record.day))
                .or_default() += record
                .priority_intervals
                .iter()
                .map(|interval| interval.duration_ms())
                .sum::<u64>();
        }
        batch
    }
}

pub(super) struct Mismatch {
    key: AccountDay,
    unsettled_ms: u64,
    submitted_ms: u64,
}

// These snapshots outlive the scheduling lock. The next report may already
// own a different dispatch by the time a subscriber formats the event.
pub(super) enum ReportEffect {
    Unchanged,
    Dispatched {
        slot: i64,
        seq: u64,
        mismatches: Vec<Mismatch>,
    },
    Covered {
        slot: i64,
        seq: u64,
        accounts: Vec<AccountDay>,
    },
    Reconciled {
        slot: i64,
        seq: u64,
        accounts: usize,
    },
}

impl ReportEffect {
    pub(super) fn log(self, issuer: Issuer) {
        match self {
            Self::Unchanged => {}
            Self::Dispatched {
                slot,
                seq,
                mismatches,
            } => {
                for Mismatch {
                    key: (account, day),
                    unsettled_ms,
                    submitted_ms,
                } in mismatches
                {
                    tracing::warn!(
                        event = "priority_reservation_mismatch",
                        ?issuer,
                        ?account,
                        day,
                        slot,
                        seq,
                        unsettled_ms,
                        submitted_ms,
                    );
                }
            }
            Self::Covered {
                slot,
                seq,
                accounts,
            } => {
                if tracing::enabled!(tracing::Level::DEBUG) {
                    for (account, day) in accounts {
                        tracing::debug!(
                            event = "priority_reservation_covered",
                            ?issuer,
                            ?account,
                            day,
                            seq,
                            slot,
                        );
                    }
                }
            }
            Self::Reconciled {
                slot,
                seq,
                accounts,
            } => tracing::debug!(
                event = "governor_priority_reconciled",
                ?issuer,
                slot,
                seq,
                accounts,
            ),
        }
    }
}

#[derive(Default)]
pub(super) struct PriorityLedger {
    issuer: Option<Issuer>,
    accounts: BTreeMap<AccountDay, Estimate>,
    changed: bool,
    day_floor: u64,
    dispatch: Dispatch,
    exhausted: Vec<Exhaustion>,
}

pub(super) struct Exhaustion {
    issuer: Issuer,
    account: AccountId,
    day: u64,
    version: u64,
    estimated_at_ms: u64,
}

impl Exhaustion {
    pub(super) fn log(self) {
        tracing::info!(
            event = "governor_priority_estimate_exhausted",
            issuer = ?self.issuer, account = ?self.account,
            day = self.day, version = self.version,
            estimated_at_ms = self.estimated_at_ms,
        );
    }
}

impl PriorityLedger {
    pub(super) fn take_exhaustions(&mut self) -> Vec<Exhaustion> {
        std::mem::take(&mut self.exhausted)
    }

    pub(super) const fn bind(&mut self, issuer: Issuer) {
        if self.issuer.is_none() {
            self.issuer = Some(issuer);
            self.changed = true;
        }
    }

    pub(super) fn take_change(&mut self) -> bool {
        std::mem::take(&mut self.changed)
    }

    pub(super) fn expire(&mut self, now: u64) {
        let day = now / DAY_SECONDS;
        if day > self.day_floor {
            self.accounts.retain(|&(_, date), _| date >= day);
            self.day_floor = day;
        }
    }

    pub(super) fn classify(&mut self, policy: SchedulingPolicy, now: u64) -> SchedulingDecision {
        let (class, allowance) = policy.class(now);
        let Some(allowance) = allowance else {
            return SchedulingDecision::Fixed(class);
        };
        if let SchedulingPolicy::Account {
            issuer,
            account,
            quota: Some(snapshot),
        } = policy
            && self.issuer == Some(issuer)
            && allowance != Allowance::Stale
            && let Some(balance) = snapshot.balance
        {
            let estimate = self.accounts.entry((account, snapshot.day)).or_default();
            estimate.refresh(snapshot.version, balance.remaining_priority_seconds);
            if allowance == Allowance::Available && estimate.exhausted() {
                return SchedulingDecision::LocalPriorityExhausted;
            }
        }
        SchedulingDecision::Authority(allowance)
    }

    pub(super) fn debit(&mut self, span: PrioritySpan, output: &mut Vec<PrioritySpan>) {
        let account = span.account;
        for (day, interval) in span.intervals() {
            let offset = day * DAY_MILLIS;
            let mut publish = |range: windshare_relay_access::usage::DayIntervalMs| {
                PrioritySpan {
                    account,
                    start_ms: offset + u64::from(range.0),
                    end_ms: offset + u64::from(range.1),
                }
                .append(output);
            };
            if day < self.day_floor {
                publish(interval);
                continue;
            }
            let key = (account, day);
            let estimate = self.accounts.entry(key).or_default();
            let delta = estimate.coverage.record(interval, publish);
            let was_exhausted = estimate.exhausted();
            estimate.debit(delta);
            if !was_exhausted && estimate.exhausted() {
                self.changed = true;
                self.exhausted.push(Exhaustion {
                    issuer: self.issuer.expect("bound issuer"),
                    account,
                    day,
                    version: estimate.version,
                    estimated_at_ms: offset + u64::from(interval.1),
                });
            }
        }
    }

    pub(super) fn dispatch(&mut self, issuer: Issuer, mut batch: Dispatch) -> ReportEffect {
        if self.issuer != Some(issuer) || batch.slot <= self.dispatch.slot {
            return ReportEffect::Unchanged;
        }
        let mut mismatches = Vec::new();
        batch.durations_ms.retain(|key, submitted_ms| {
            let Some(estimate) = self.accounts.get(key) else {
                return false;
            };
            if *submitted_ms > estimate.unsettled_ms {
                mismatches.push(Mismatch {
                    key: *key,
                    unsettled_ms: estimate.unsettled_ms,
                    submitted_ms: *submitted_ms,
                });
                return false;
            }
            true
        });
        self.dispatch = batch;
        ReportEffect::Dispatched {
            slot: self.dispatch.slot,
            seq: self.dispatch.seq,
            mismatches,
        }
    }

    pub(super) fn observe_status(
        &mut self,
        issuer: Issuer,
        seq: u64,
        mut balances: Vec<AccountDay>,
    ) -> ReportEffect {
        if self.issuer != Some(issuer) || seq < self.dispatch.seq {
            return ReportEffect::Unchanged;
        }
        // A covering cursor retires the reservation, but the durable row
        // still retries for its receipt. Reuse the input for the covered keys.
        balances.retain(|key| {
            if let Some(duration_ms) = self.dispatch.durations_ms.remove(key)
                && let Some(estimate) = self.accounts.get_mut(key)
            {
                estimate.settle(duration_ms);
                self.changed = true;
                return true;
            }
            false
        });
        ReportEffect::Covered {
            slot: self.dispatch.slot,
            seq,
            accounts: balances,
        }
    }

    pub(super) fn finish(&mut self, issuer: Issuer, slot: i64) -> ReportEffect {
        if self.issuer != Some(issuer)
            || slot != self.dispatch.slot
            || self.dispatch.durations_ms.is_empty()
        {
            return ReportEffect::Unchanged;
        }
        self.changed = true;
        let accounts = self.dispatch.durations_ms.len();
        for (key, duration_ms) in std::mem::take(&mut self.dispatch.durations_ms) {
            if let Some(estimate) = self.accounts.get_mut(&key) {
                estimate.settle(duration_ms);
            }
        }
        ReportEffect::Reconciled {
            slot,
            seq: self.dispatch.seq,
            accounts,
        }
    }
}

#[cfg(test)]
#[path = "priority_ledger_tests.rs"]
mod tests;
