//! Lightweight per-account local priority balance estimate. Tracks only the
//! latest authority balance and unreflected local spend, self-healing when the
//! outbox drains and a fresh authority snapshot arrives.
use super::{PrioritySpan, SchedulingDecision};
use crate::node::access::SchedulingPolicy;
use std::{collections::BTreeMap, time::Duration};
use windshare_relay_access::{
    AccountId, Issuer,
    entitlement::{Allowance, DAY_SECONDS},
    usage::{DAY_MILLIS, DayIntervalMs, MILLIS_PER_SECOND},
};

type AccountDay = (AccountId, u64);

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub(super) struct AuthorityBaseline {
    pub version: u64,
    pub remaining_ms: u64,
}

impl AuthorityBaseline {
    pub(super) const fn from_seconds(version: u64, remaining_seconds: u64) -> Self {
        Self {
            version,
            remaining_ms: remaining_seconds.saturating_mul(MILLIS_PER_SECOND),
        }
    }
}

#[derive(Default)]
struct Estimate {
    baseline: Option<AuthorityBaseline>,
    // Highest UTC millisecond debited today; clips backward wall-clock overlap
    // without maintaining a full local interval index.
    last_end_ms: u32,
    // Already-checkpointed spend waiting for authority delivery and refresh.
    in_flight_epoch: u64,
    in_flight_ms: u64,
    // Spend accrued in the active checkpoint epoch (not yet flushed).
    current_epoch: u64,
    current_ms: u64,
}

impl Estimate {
    const fn roll_current(&mut self, ledger_epoch: u64) {
        if self.current_ms != 0 && self.current_epoch < ledger_epoch {
            self.in_flight_ms = self.in_flight_ms.saturating_add(self.current_ms);
            self.in_flight_epoch = self.current_epoch;
            self.current_ms = 0;
        }
    }

    const fn unreflected_ms(&self) -> u64 {
        self.in_flight_ms.saturating_add(self.current_ms)
    }

    const fn exhausted(&self) -> bool {
        match self.baseline {
            Some(baseline) => self.unreflected_ms() >= baseline.remaining_ms,
            None => false,
        }
    }

    fn debit(&mut self, interval: DayIntervalMs, ledger_epoch: u64) {
        self.roll_current(ledger_epoch);
        let start = interval.0.max(self.last_end_ms);
        if interval.1 <= start {
            return;
        }
        self.last_end_ms = interval.1;
        self.current_epoch = ledger_epoch;
        self.current_ms = self
            .current_ms
            .saturating_add(u64::from(interval.1 - start));
    }

    fn refresh(
        &mut self,
        version: u64,
        remaining_seconds: u64,
        ledger_epoch: u64,
        settled_epoch: u64,
    ) {
        self.roll_current(ledger_epoch);
        let next = AuthorityBaseline::from_seconds(version, remaining_seconds);
        match self.baseline {
            None => {
                self.baseline = Some(next);
            }
            Some(previous) if next.version > previous.version => {
                let decrease_ms = previous.remaining_ms.saturating_sub(next.remaining_ms);
                // Offset already-checkpointed spend before current-epoch spend so
                // a settled report cannot forgive service earned after flush.
                let from_in_flight = decrease_ms.min(self.in_flight_ms);
                self.in_flight_ms -= from_in_flight;
                self.current_ms = self.current_ms.saturating_sub(decrease_ms - from_in_flight);
                self.baseline = Some(next);
            }
            Some(_) => {}
        }
        // Once all checkpointed batches through `in_flight_epoch` are delivered
        // (or quarantined) and followed by a fresh authority balance, retire any
        // residual in-flight drift (limit increases, conflicts, late peer overlaps).
        if self.in_flight_ms != 0 && self.in_flight_epoch <= settled_epoch {
            self.in_flight_ms = 0;
        }
    }
}

pub(super) struct Exhaustion {
    issuer: Issuer,
    account: AccountId,
    day: u64,
    version: u64,
    estimated_at_ms: u64,
    authority_ms: u64,
    unreflected_ms: u64,
    in_flight_ms: u64,
}

impl Exhaustion {
    pub(super) fn log(self) {
        tracing::info!(
            event = "governor_priority_estimate_exhausted",
            issuer = ?self.issuer,
            account = ?self.account,
            day = self.day,
            version = self.version,
            estimated_at_ms = self.estimated_at_ms,
            authority_ms = self.authority_ms,
            unreflected_ms = self.unreflected_ms,
            in_flight_ms = self.in_flight_ms,
        );
    }
}

pub(super) struct PriorityLedger {
    issuer: Option<Issuer>,
    accounts: BTreeMap<AccountDay, Estimate>,
    changed: bool,
    day_floor: u64,
    // Starts at 1 so `in_flight_epoch <= 0` is never true before any settlement.
    epoch: u64,
    exhausted: Vec<Exhaustion>,
}

impl Default for PriorityLedger {
    fn default() -> Self {
        Self {
            issuer: None,
            accounts: BTreeMap::new(),
            changed: false,
            day_floor: 0,
            epoch: 1,
            exhausted: Vec::new(),
        }
    }
}

impl PriorityLedger {
    pub(super) fn pending_debits(&self, issuer: Issuer, day: u64) -> Vec<(AccountId, u64)> {
        if self.issuer != Some(issuer) {
            return Vec::new();
        }
        self.accounts
            .iter()
            .filter_map(|(&(account, date), estimate)| {
                if date != day || estimate.unreflected_ms() == 0 {
                    return None;
                }
                let latest = if estimate.current_ms > 0 {
                    estimate.current_epoch
                } else {
                    estimate.in_flight_epoch
                };
                Some((account, latest))
            })
            .collect()
    }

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

    /// Marks the boundary between debits already drained to `Collector` and
    /// debits earned after this checkpoint.
    pub(super) const fn advance_epoch(&mut self) -> u64 {
        let checkpointed = self.epoch;
        self.epoch = self.epoch.saturating_add(1);
        checkpointed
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
            settled_epoch,
        } = policy
            && self.issuer == Some(issuer)
            && allowance != Allowance::Stale
            && let Some(balance) = snapshot.balance
            && let Some(estimate) = self.accounts.get_mut(&(account, snapshot.day))
        {
            estimate.refresh(
                snapshot.version,
                balance.remaining_priority_seconds,
                self.epoch,
                settled_epoch,
            );
            if allowance == Allowance::Available && estimate.exhausted() {
                return SchedulingDecision::LocalPriorityExhausted;
            }
        }
        SchedulingDecision::Authority(allowance)
    }

    pub(super) fn debit(
        &mut self,
        span: PrioritySpan,
        output: &mut Vec<PrioritySpan>,
        mut seed: impl FnMut(Issuer, AccountId, u64, u64) -> Option<AuthorityBaseline>,
    ) {
        let account = span.account;
        for (day, interval) in span.intervals() {
            let offset = day * DAY_MILLIS;
            PrioritySpan {
                account,
                start_ms: offset + u64::from(interval.0),
                end_ms: offset + u64::from(interval.1),
            }
            .append(output);
            if day < self.day_floor {
                continue;
            }
            let Some(issuer) = self.issuer else {
                continue;
            };
            let key = (account, day);
            let mut needs_seed_refresh = false;
            let estimate = self.accounts.entry(key).or_insert_with(|| {
                // `interval` is half-open `[start, end)`; use its last included millisecond so
                // whole-second boundaries (`DAY_MILLIS` or `valid_until`) stay inside the window.
                let at_sec = day
                    .saturating_mul(DAY_SECONDS)
                    .saturating_add(u64::from(interval.1 - 1) / MILLIS_PER_SECOND);
                let baseline = seed(issuer, account, day, at_sec);
                needs_seed_refresh = baseline.is_none();
                Estimate {
                    baseline,
                    ..Estimate::default()
                }
            });
            if needs_seed_refresh {
                self.changed = true;
            }
            let was_exhausted = estimate.exhausted();
            estimate.debit(interval, self.epoch);
            if !was_exhausted && estimate.exhausted() {
                self.changed = true;
                let baseline = estimate.baseline.expect("exhausted requires baseline");
                self.exhausted.push(Exhaustion {
                    issuer,
                    account,
                    day,
                    version: baseline.version,
                    estimated_at_ms: offset + u64::from(interval.1),
                    authority_ms: baseline.remaining_ms,
                    unreflected_ms: estimate.unreflected_ms(),
                    in_flight_ms: estimate.in_flight_ms,
                });
            }
        }
    }

    #[cfg(test)]
    pub(super) const fn tracked_accounts(&self) -> usize {
        self.accounts.len()
    }
}

#[cfg(test)]
#[path = "priority_ledger_tests.rs"]
mod tests;
