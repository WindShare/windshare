//! A quota version orders snapshots. Only a receipt for this node's usage,
//! followed by a balance covering its sequence, settles a local debit.
use super::PrioritySpan;
use crate::node::access::SchedulingPolicy;
use std::collections::BTreeMap;
use windshare_relay_access::{
    AccountId, Issuer,
    entitlement::{Allowance, Class, DAY_SECONDS},
    usage::{DAY_MILLIS, MILLIS_PER_SECOND},
};

#[derive(Default)]
struct Receipts {
    through: u64,
    duration_ms: u64,
}

#[derive(Default)]
struct Estimate {
    day: u64,
    version: u64,
    authority_ms: u64,
    unsettled_ms: u64,
    received: Receipts,
}

impl Estimate {
    const fn exhausted(&self) -> bool {
        self.unsettled_ms >= self.authority_ms
    }
}

#[derive(Default)]
pub(super) struct Limits {
    issuer: Option<Issuer>,
    accounts: BTreeMap<AccountId, Estimate>,
    changed: bool,
    day: u64,
    last_receipt: u64,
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
        if day > self.day {
            self.accounts.retain(|_, estimate| estimate.day >= day);
            self.day = day;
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
            let estimate = self.accounts.entry(account).or_default();
            if estimate.day != snapshot.day {
                *estimate = Estimate {
                    day: snapshot.day,
                    ..Estimate::default()
                };
            }
            // A policy increase can grant additional time. A renewal, byte-only
            // report or another node's revision cannot erase outstanding service.
            estimate.version = snapshot.version;
            estimate.authority_ms = balance
                .remaining_priority_seconds
                .saturating_mul(MILLIS_PER_SECOND);
            if estimate.exhausted() {
                return (Class::Standard, Some(Allowance::PrioritySpent));
            }
        }
        (class, allowance)
    }

    pub(super) fn debit(&mut self, span: PrioritySpan) {
        let PrioritySpan {
            account,
            start_ms,
            end_ms,
        } = span;
        let Some(estimate) = self.accounts.get_mut(&account) else {
            return;
        };
        let start = estimate.day.saturating_mul(DAY_MILLIS);
        let end = start.saturating_add(DAY_MILLIS);
        let delta = end_ms.min(end).saturating_sub(start_ms.max(start));
        let was_exhausted = estimate.exhausted();
        estimate.unsettled_ms = estimate.unsettled_ms.saturating_add(delta);
        if !was_exhausted && estimate.exhausted() {
            self.changed = true;
            tracing::info!(
                event = "governor_priority_estimate_exhausted",
                issuer = ?self.issuer.expect("bound issuer"), ?account,
                day = estimate.day, version = estimate.version,
                estimated_at_ms = end_ms.min(end),
            );
        }
    }

    pub(super) fn received(
        &mut self,
        issuer: Issuer,
        seq: u64,
        durations: &[(AccountId, u64, u64)],
    ) {
        if self.issuer != Some(issuer) || seq <= self.last_receipt {
            return;
        }
        self.last_receipt = seq;
        for &(account, day, millis) in durations {
            if let Some(estimate) = self.accounts.get_mut(&account)
                && estimate.day == day
            {
                let received = &mut estimate.received;
                received.through = seq;
                received.duration_ms = received
                    .duration_ms
                    .saturating_add(millis)
                    .min(estimate.unsettled_ms);
            }
        }
    }

    pub(super) fn reconcile(
        &mut self,
        issuer: Issuer,
        acknowledged_seq: u64,
        balances: &[(AccountId, u64)],
    ) {
        if self.issuer != Some(issuer) {
            return;
        }
        // The reporter delivers batches in order. Coalesce their receipts until
        // a single status includes them all and this account's daily balance.
        for &(account, day) in balances {
            let Some(estimate) = self.accounts.get_mut(&account) else {
                continue;
            };
            if estimate.day != day
                || estimate.received.duration_ms == 0
                || estimate.received.through > acknowledged_seq
            {
                continue;
            }
            let receipt = std::mem::take(&mut estimate.received);
            estimate.unsettled_ms -= receipt.duration_ms;
            self.changed = true;
            tracing::debug!(
                event = "governor_priority_reconciled",
                ?issuer,
                ?account,
                day,
                acknowledged_seq,
                settled_ms = receipt.duration_ms,
                unsettled_ms = estimate.unsettled_ms,
            );
        }
    }
}

#[cfg(test)]
#[path = "limits_tests.rs"]
mod tests;
