use super::TICK;
use std::{
    collections::BTreeMap,
    time::{Duration, SystemTime, UNIX_EPOCH},
};
use tokio::time::Instant;
use windshare_relay_access::{AccountId, Issuer, Principal, entitlement::Class};

const CHARGE_THRESHOLD: Duration = Duration::from_millis(150);
// A descheduled process cannot vouch for contention while its scheduler was stopped.
const MAX_STEP: Duration = Duration::from_millis(25);

#[derive(Clone, Copy)]
pub(super) struct Sample {
    pub(super) monotonic: Instant,
    pub(super) utc: Duration,
}

impl Sample {
    pub(super) fn now(monotonic: Instant) -> Self {
        let utc = SystemTime::now()
            .duration_since(UNIX_EPOCH)
            .unwrap_or_default();
        Self { monotonic, utc }
    }
}

#[derive(Clone, Copy, PartialEq, Eq)]
pub(super) enum Pressure {
    Saturated,
    Handoff,
    Idle,
}

#[derive(Default)]
pub(super) struct Candidates {
    first: Option<Principal>,
    competition: bool,
    accounts: Vec<AccountId>,
}

impl Candidates {
    pub(super) fn clear(&mut self) {
        self.first = None;
        self.competition = false;
        self.accounts.clear();
    }

    pub(super) fn accounts(&mut self) -> &[AccountId] {
        if !self.competition {
            return &[];
        }
        self.accounts.sort_unstable();
        self.accounts.dedup();
        &self.accounts
    }

    pub(super) fn add(&mut self, principal: Principal, class: Class, issuer: Issuer) {
        if class == Class::Owner {
            return;
        }
        if !self.competition {
            self.competition = *self.first.get_or_insert(principal) != principal;
        }
        if class == Class::Priority
            && let Principal::Account {
                issuer: actual,
                account,
            } = principal
            && actual == issuer
        {
            self.accounts.push(account);
        }
    }
}

#[derive(Default)]
struct AccountEpisode {
    active: bool,
    second: u64,
    accumulated: Duration,
}

impl AccountEpisode {
    fn accrue(
        &mut self,
        second: u64,
        duration: Duration,
        account: AccountId,
        emitted: &mut Vec<(AccountId, u64)>,
    ) {
        if self.second != second {
            self.second = second;
            self.accumulated = Duration::ZERO;
        }
        let previous = self.accumulated;
        self.accumulated += duration;
        if previous < CHARGE_THRESHOLD && self.accumulated >= CHARGE_THRESHOLD {
            emitted.push((account, second));
        }
    }
}

#[derive(Default)]
pub(super) struct Episodes {
    previous: Option<Instant>,
    handoff_until: Option<Instant>,
    last_saturated: Option<Instant>,
    accounts: BTreeMap<AccountId, AccountEpisode>,
}

impl Episodes {
    fn handoff_deadline(&self, now: Instant) -> Option<Instant> {
        self.last_saturated
            .map(|last| last + TICK)
            .filter(|&deadline| now < deadline)
    }

    /// Only saturation can open an episode, and handoff can only bridge one
    /// within `TICK` of the last saturation sample. Outside those windows,
    /// `observe` ignores candidate accounts.
    pub(super) fn needs_candidates(&self, pressure: Pressure, now: Instant) -> bool {
        match pressure {
            Pressure::Saturated => true,
            Pressure::Handoff => self.handoff_deadline(now).is_some(),
            Pressure::Idle => false,
        }
    }

    pub(super) fn observe(
        &mut self,
        at: Sample,
        pressure: Pressure,
        accounts: &[AccountId],
    ) -> Vec<(AccountId, u64)> {
        let mut emitted = Vec::new();
        let previous = self.previous.replace(at.monotonic).unwrap_or(at.monotonic);
        let end = self
            .handoff_until
            .take()
            .map_or(at.monotonic, |deadline| deadline.min(at.monotonic));
        let elapsed = end.saturating_duration_since(previous).min(MAX_STEP);
        let wall_end = at
            .utc
            .saturating_sub(at.monotonic.saturating_duration_since(end));
        let wall_start = wall_end.saturating_sub(elapsed);
        self.handoff_until = match (pressure, !accounts.is_empty()) {
            (Pressure::Saturated, true) => {
                self.last_saturated = Some(at.monotonic);
                None
            }
            (Pressure::Handoff, true) => self.handoff_deadline(at.monotonic),
            _ => {
                self.last_saturated = None;
                None
            }
        };
        let handoff_active = self.handoff_until.is_some();
        self.accounts.retain(|&account, episode| {
            if episode.active && !elapsed.is_zero() {
                let boundary = Duration::from_secs(wall_start.as_secs().saturating_add(1));
                let split = boundary.min(wall_end);
                episode.accrue(
                    wall_start.as_secs(),
                    split.saturating_sub(wall_start),
                    account,
                    &mut emitted,
                );
                if split < wall_end {
                    episode.accrue(
                        split.as_secs(),
                        wall_end.saturating_sub(split),
                        account,
                        &mut emitted,
                    );
                }
            }
            // Saturation renews competing accounts directly; handoff only bridges
            // an already-active episode within `TICK` of the last saturation sample.
            episode.active = match pressure {
                Pressure::Saturated => accounts.binary_search(&account).is_ok(),
                Pressure::Handoff => {
                    handoff_active && episode.active && accounts.binary_search(&account).is_ok()
                }
                Pressure::Idle => false,
            };
            episode.active || episode.second == at.utc.as_secs()
        });
        if pressure == Pressure::Saturated {
            for &account in accounts {
                self.accounts.entry(account).or_insert(AccountEpisode {
                    active: true,
                    second: 0,
                    accumulated: Duration::ZERO,
                });
            }
        }
        emitted
    }

    #[cfg(test)]
    pub(super) fn is_active(&self, account: AccountId) -> bool {
        self.accounts.get(&account).is_some_and(|e| e.active)
    }
}
