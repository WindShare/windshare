//! One local debit per account and UTC day. Dispatch identifies which debits
//! a receipt can settle, without changing the scheduling estimate.
use super::{PrioritySpan, SchedulingDecision};
use crate::node::access::SchedulingPolicy;
use std::{
    collections::{BTreeMap, VecDeque},
    time::Duration,
};
use windshare_relay_access::{
    AccountId, Issuer,
    entitlement::{Allowance, DAY_SECONDS},
    usage::{DAY_MILLIS, DayIntervalMs, MAX_RECORD_INTERVALS, MILLIS_PER_SECOND, UsageRecord},
};

#[path = "service_coverage.rs"]
mod service_coverage;
use service_coverage::Coverage;

type AccountDay = (AccountId, u64);

// Entitlements report a balance, not the peer's intervals. Treat a decrease
// as possible overlap only for service already elapsed when we observed it.
// Separate cutoffs prevent a later refresh from extending an older decrease.
struct BalanceDrop {
    before_ms: u32,
    unmatched_ms: u64,
}

#[derive(Default)]
struct PendingOverlap(VecDeque<BalanceDrop>);

impl PendingOverlap {
    fn observe(&mut self, utc: Duration, unmatched_ms: u64) {
        if unmatched_ms == 0 && self.0.is_empty() {
            return;
        }
        let before_ms = u32::try_from(utc.as_millis() % u128::from(DAY_MILLIS))
            .expect("UTC millisecond within day");
        // A clock rollback cannot carry an old cutoff into new service.
        while self.0.back().is_some_and(|drop| drop.before_ms > before_ms) {
            self.0.pop_back();
        }
        if unmatched_ms == 0 || before_ms == 0 {
            return;
        }
        if let Some(last) = self.0.back_mut()
            && last.before_ms == before_ms
        {
            last.unmatched_ms += unmatched_ms;
            return;
        }
        // Bound speculative history like the local coverage index. Losing an
        // old estimate cannot discard usage or extend a discount into the future.
        if self.0.len() == MAX_RECORD_INTERVALS {
            self.0.pop_front();
        }
        self.0.push_back(BalanceDrop {
            before_ms,
            unmatched_ms,
        });
    }

    fn consume(&mut self, DayIntervalMs(start, end): DayIntervalMs) -> u64 {
        let mut cursor = start;
        while let Some(drop) = self.0.front_mut() {
            let eligible = end.min(drop.before_ms).saturating_sub(cursor);
            let matched = u64::from(eligible).min(drop.unmatched_ms);
            cursor += u32::try_from(matched).expect("bounded by service interval");
            drop.unmatched_ms -= matched;
            if drop.unmatched_ms == 0 || end >= drop.before_ms {
                self.0.pop_front();
            }
            if cursor == end {
                break;
            }
        }
        u64::from(cursor - start)
    }
}

#[derive(Default)]
struct Estimate {
    version: u64,
    authority_ms: u64,
    unsettled_ms: u64,
    reserved_ms: u64,
    coverage: Coverage,
    pending_overlap: PendingOverlap,
}

impl Estimate {
    fn refresh(&mut self, version: u64, remaining_seconds: u64, utc: Duration) {
        let remaining_ms = remaining_seconds.saturating_mul(MILLIS_PER_SECOND);
        let decrease_ms = self.authority_ms.saturating_sub(remaining_ms);
        // The existing reservation has first claim, including a batch whose
        // receipt arrived with this balance. Only the excess can cover late turns.
        let matched_ms = decrease_ms.min(self.reserved_ms);
        self.pending_overlap.observe(utc, decrease_ms - matched_ms);
        self.reserved_ms = (self.reserved_ms - matched_ms).min(self.unsettled_ms);
        self.authority_ms = remaining_ms;
        self.version = version;
    }

    const fn exhausted(&self) -> bool {
        self.reserved_ms >= self.authority_ms
    }

    fn debit(&mut self, interval: DayIntervalMs, mut publish: impl FnMut(DayIntervalMs)) {
        // Only newly published gaps can consume overlap. The authority still
        // needs their full duration for interval union and receipt matching.
        let mut matched_ms = 0;
        let duration_ms = self.coverage.record(interval, |gap| {
            matched_ms += self.pending_overlap.consume(gap);
            publish(gap);
        });
        self.unsettled_ms += duration_ms;
        self.reserved_ms += duration_ms - matched_ms;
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
    authority_ms: u64,
    reserved_ms: u64,
    unsettled_ms: u64,
}

impl Exhaustion {
    pub(super) fn log(self) {
        tracing::info!(
            event = "governor_priority_estimate_exhausted",
            issuer = ?self.issuer, account = ?self.account,
            day = self.day, version = self.version,
            estimated_at_ms = self.estimated_at_ms,
            authority_ms = self.authority_ms, reserved_ms = self.reserved_ms,
            unsettled_ms = self.unsettled_ms,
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

    pub(super) fn classify_at(
        &mut self,
        policy: SchedulingPolicy,
        utc: Duration,
    ) -> SchedulingDecision {
        let (class, allowance) = policy.class(utc.as_secs());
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
            estimate.refresh(snapshot.version, balance.remaining_priority_seconds, utc);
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
            let mut publish = |range: DayIntervalMs| {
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
            let was_exhausted = estimate.exhausted();
            estimate.debit(interval, publish);
            if !was_exhausted && estimate.exhausted() {
                self.changed = true;
                self.exhausted.push(Exhaustion {
                    issuer: self.issuer.expect("bound issuer"),
                    account,
                    day,
                    version: estimate.version,
                    estimated_at_ms: offset + u64::from(interval.1),
                    authority_ms: estimate.authority_ms,
                    reserved_ms: estimate.reserved_ms,
                    unsettled_ms: estimate.unsettled_ms,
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
