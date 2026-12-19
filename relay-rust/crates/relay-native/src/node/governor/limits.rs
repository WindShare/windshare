//! The scheduler may spend its own remaining allowance before the next
//! heartbeat. Only a newer authority decision can replenish that allowance.
use crate::node::access::SchedulingPolicy;
use std::collections::BTreeMap;
use windshare_relay_access::{
    AccountId, Issuer,
    entitlement::{Allowance, Class},
    usage::{DAY_MILLIS, MILLIS_PER_SECOND},
};

struct Estimate {
    day: u64,
    version: u64,
    remaining_ms: u64,
}

#[derive(Default)]
pub(super) struct Limits {
    issuer: Option<Issuer>,
    accounts: BTreeMap<AccountId, Estimate>,
    changed: bool,
    day: u64,
}

impl Limits {
    pub(super) const fn bind(&mut self, issuer: Issuer) {
        // The collector binds once, possibly after the first lane was registered.
        if self.issuer.is_none() {
            self.issuer = Some(issuer);
            self.changed = true;
        }
    }

    pub(super) fn take_change(&mut self) -> bool {
        std::mem::take(&mut self.changed)
    }

    pub(super) fn expire(&mut self, now: u64) {
        // A lease can expire and renew with the same usage revision. Keep
        // debits for that revision as long as the authority's daily watermark.
        let day = now / windshare_relay_access::entitlement::DAY_SECONDS;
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
            let fresh = || Estimate {
                day: snapshot.day,
                version: snapshot.version,
                remaining_ms: balance
                    .remaining_priority_seconds
                    .saturating_mul(MILLIS_PER_SECOND),
            };
            let estimate = self.accounts.entry(account).or_insert_with(fresh);
            if (estimate.day, estimate.version) != (snapshot.day, snapshot.version) {
                *estimate = fresh();
            }
            if estimate.remaining_ms == 0 {
                return (Class::Standard, Some(Allowance::PrioritySpent));
            }
        }
        (class, allowance)
    }

    pub(super) fn debit(&mut self, account: AccountId, end_ms: u64, duration_ms: u64) {
        if duration_ms == 0 {
            return;
        }
        let Some(estimate) = self.accounts.get_mut(&account) else {
            return;
        };
        let start = estimate.day.saturating_mul(DAY_MILLIS);
        let end = start.saturating_add(DAY_MILLIS);
        let delta = end_ms
            .min(end)
            .saturating_sub(end_ms.saturating_sub(duration_ms).max(start));
        if estimate.remaining_ms != 0 {
            estimate.remaining_ms = estimate.remaining_ms.saturating_sub(delta);
            if estimate.remaining_ms == 0 {
                self.changed = true;
                tracing::info!(
                    event = "governor_priority_estimate_exhausted",
                    issuer = ?self.issuer.expect("bound issuer"), ?account,
                    day = estimate.day, version = estimate.version,
                    estimated_at_ms = end_ms.min(end),
                );
            }
        }
    }
}
