//! The reporter sends one durable outbox slot at a time. Detach its exact
//! debit before I/O so neither a retry nor its receipt can consume later work.
use super::PrioritySpan;
use crate::node::access::SchedulingPolicy;
use std::collections::BTreeMap;
use windshare_relay_access::{
    AccountId, Issuer,
    entitlement::{Allowance, Class, DAY_SECONDS},
    usage::{DAY_MILLIS, MILLIS_PER_SECOND, UsageRecord},
};

#[path = "service_coverage.rs"]
mod service_coverage;
use service_coverage::Coverage;

#[derive(Default)]
struct Estimate {
    version: u64,
    authority_ms: u64,
    pending_ms: u64,
    coverage: Coverage,
}

struct Reservation {
    duration_ms: u64,
    before_ms: u64,
}

impl Estimate {
    fn exhausted(&self, reservation: Option<&Reservation>) -> bool {
        let reserved = reservation.map_or(0, |r| {
            // A ticket or lookup can race a successful write whose reply was
            // lost. Only the dispatched amount can overlap a balance decrease.
            r.duration_ms
                .saturating_sub(r.before_ms.saturating_sub(self.authority_ms))
        });
        self.pending_ms.saturating_add(reserved) >= self.authority_ms
    }
}

#[derive(Default)]
pub(super) struct Dispatch {
    slot: i64,
    seq: u64,
    reservations: BTreeMap<(AccountId, u64), Reservation>,
}

impl Dispatch {
    pub(super) fn from_records(slot: i64, seq: u64, records: &[UsageRecord]) -> Self {
        let mut batch = Self {
            slot,
            seq,
            ..Self::default()
        };
        // Records can be split at the wire limit. Sum their canonical spans
        // outside the scheduling lock, never the authority's net charge.
        for record in records.iter().filter(|r| !r.priority_intervals.is_empty()) {
            let item = batch
                .reservations
                .entry((record.account, record.day))
                .or_insert(Reservation {
                    duration_ms: 0,
                    before_ms: 0,
                });
            item.duration_ms += record
                .priority_intervals
                .iter()
                .map(|interval| interval.duration_ms())
                .sum::<u64>();
        }
        batch
    }
}

#[derive(Default)]
pub(super) struct Limits {
    issuer: Option<Issuer>,
    accounts: BTreeMap<(AccountId, u64), Estimate>,
    changed: bool,
    day_floor: u64,
    dispatch: Dispatch,
}

impl Limits {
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

    pub(super) fn classify(
        &mut self,
        policy: SchedulingPolicy,
        now: u64,
    ) -> (Class, Option<Allowance>) {
        let (class, allowance) = policy.class(now);
        if let SchedulingPolicy::Account {
            issuer,
            account,
            quota: Some(snapshot),
        } = policy
            && self.issuer == Some(issuer)
            && class == Class::Priority
            && let Some(balance) = snapshot.balance
        {
            let key = (account, snapshot.day);
            let estimate = self.accounts.entry(key).or_default();
            estimate.version = snapshot.version;
            estimate.authority_ms = balance
                .remaining_priority_seconds
                .saturating_mul(MILLIS_PER_SECOND);
            if estimate.exhausted(self.dispatch.reservations.get(&key)) {
                return (Class::Standard, Some(Allowance::PrioritySpent));
            }
        }
        (class, allowance)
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
            let reservation = self.dispatch.reservations.get(&key);
            let was_exhausted = estimate.exhausted(reservation);
            estimate.pending_ms += delta;
            if !was_exhausted && estimate.exhausted(reservation) {
                self.changed = true;
                tracing::info!(
                    event = "governor_priority_estimate_exhausted",
                    issuer = ?self.issuer.expect("bound issuer"), ?account,
                    day, version = estimate.version,
                    estimated_at_ms = offset + u64::from(interval.1),
                );
            }
        }
    }

    pub(super) fn dispatch(&mut self, issuer: Issuer, mut batch: Dispatch) {
        if self.issuer != Some(issuer) || batch.slot <= self.dispatch.slot {
            return;
        }
        batch.reservations.retain(|key, reservation| {
            let Some(estimate) = self.accounts.get_mut(key) else {
                return false;
            };
            reservation.before_ms = estimate.authority_ms;
            let Some(remaining) = estimate.pending_ms.checked_sub(reservation.duration_ms) else {
                tracing::warn!(
                    event = "priority_reservation_mismatch",
                    ?issuer,
                    account = ?key.0,
                    day = key.1,
                    slot = batch.slot,
                    seq = batch.seq,
                    pending_ms = estimate.pending_ms,
                    submitted_ms = reservation.duration_ms,
                );
                return false;
            };
            estimate.pending_ms = remaining;
            true
        });
        self.changed |= !self.dispatch.reservations.is_empty();
        self.dispatch = batch;
    }

    pub(super) fn observe_status(
        &mut self,
        issuer: Issuer,
        seq: u64,
        balances: &[(AccountId, u64)],
    ) {
        if self.issuer != Some(issuer) || seq < self.dispatch.seq {
            return;
        }
        // A signed cursor may cover a lost response. Stop reserving against
        // those snapshots, but keep retrying the exact outbox row for a receipt.
        for &(account, day) in balances {
            if self.dispatch.reservations.remove(&(account, day)).is_some() {
                self.changed = true;
                tracing::debug!(
                    event = "priority_reservation_covered",
                    ?issuer,
                    ?account,
                    day,
                    seq,
                    slot = self.dispatch.slot
                );
            }
        }
    }

    pub(super) fn finish(&mut self, issuer: Issuer, slot: i64) {
        if self.issuer == Some(issuer)
            && slot == self.dispatch.slot
            && !self.dispatch.reservations.is_empty()
        {
            self.changed = true;
            tracing::debug!(
                event = "governor_priority_reconciled",
                ?issuer,
                slot,
                seq = self.dispatch.seq,
                accounts = self.dispatch.reservations.len()
            );
            self.dispatch.reservations.clear();
        }
    }
}

#[cfg(test)]
#[path = "limits_tests.rs"]
mod tests;
