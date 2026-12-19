use super::{PrioritySpan, TICK, pacing::CATCH_UP_WINDOW};
use std::{
    collections::BTreeMap,
    time::{Duration, SystemTime, UNIX_EPOCH},
};
use tokio::time::Instant;
use windshare_relay_access::{AccountId, Issuer, Principal, entitlement::Class};

#[path = "episode.rs"]
mod episode;
use episode::{Episode, Output};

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
pub(super) struct Episodes {
    anchor: Option<Sample>,
    handoff_until: Option<Instant>,
    last_saturated: Option<Instant>,
    accounts: BTreeMap<AccountId, Episode>,
}

impl Episodes {
    fn handoff_deadline(&self, now: Instant) -> Option<Instant> {
        self.last_saturated
            .map(|last| last + TICK)
            .filter(|&deadline| now < deadline)
    }

    pub(super) fn needs_candidates(&self, pressure: Pressure, now: Instant) -> bool {
        match pressure {
            Pressure::Saturated => true,
            Pressure::Handoff => self.handoff_deadline(now).is_some(),
            Pressure::Idle => false,
        }
    }

    // Project an uninterrupted transfer from one anchor so clock-read jitter
    // cannot fragment the same service differently at different polling rates.
    fn project(&mut self, at: Sample) -> Sample {
        let anchor = self.anchor.get_or_insert(at);
        let utc = anchor.utc + at.monotonic.saturating_duration_since(anchor.monotonic);
        if utc.abs_diff(at.utc) <= CATCH_UP_WINDOW {
            Sample { utc, ..at }
        } else {
            *anchor = at;
            at
        }
    }

    pub(super) fn schedule(
        &mut self,
        at: Sample,
        pressure: Pressure,
        accounts: &[AccountId],
        refill: impl Fn(AccountId) -> Option<Duration>,
        debit: impl FnMut(PrioritySpan),
    ) -> Vec<PrioritySpan> {
        let at = self.project(at);
        let end = self
            .handoff_until
            .take()
            .map_or(at.monotonic, |t| t.min(at.monotonic));
        match pressure {
            Pressure::Saturated if !accounts.is_empty() => self.last_saturated = Some(at.monotonic),
            Pressure::Handoff if !accounts.is_empty() => {
                self.handoff_until = self.handoff_deadline(at.monotonic);
            }
            _ => self.last_saturated = None,
        }
        let mut output = Output {
            emitted: Vec::new(),
            debit,
        };
        self.accounts.retain(|&account, episode| {
            let grant = refill(account);
            episode.confirm(account, at, end, grant, &mut output);
            let competing = match pressure {
                Pressure::Saturated => true,
                Pressure::Handoff => self.handoff_until.is_some() && episode.active(),
                Pressure::Idle => false,
            } && accounts.binary_search(&account).is_ok();
            episode.update(
                at.monotonic,
                competing,
                grant.is_some(),
                &mut output.emitted,
            )
        });
        if pressure == Pressure::Saturated {
            for &account in accounts {
                self.accounts
                    .entry(account)
                    .or_insert_with(|| Episode::start(at.monotonic, refill(account).is_some()));
            }
        }
        output.emitted
    }

    pub(super) fn checkpoint(
        &mut self,
        at: Sample,
        debit: impl FnMut(PrioritySpan),
    ) -> Vec<PrioritySpan> {
        let at = self.project(at);
        let end = self
            .handoff_until
            .map_or(at.monotonic, |t| t.min(at.monotonic));
        let mut output = Output {
            emitted: Vec::new(),
            debit,
        };
        for (&account, episode) in &mut self.accounts {
            episode.confirm(account, at, end, None, &mut output);
            episode.publish(&mut output.emitted);
        }
        output.emitted
    }

    #[cfg(test)]
    pub(super) fn observe(
        &mut self,
        at: Sample,
        pressure: Pressure,
        served: &[AccountId],
    ) -> Vec<PrioritySpan> {
        self.schedule(
            at,
            pressure,
            served,
            |id| served.contains(&id).then_some(TICK),
            |_| {},
        )
    }

    #[cfg(test)]
    pub(super) fn is_active(&self, account: AccountId) -> bool {
        self.accounts.get(&account).is_some_and(Episode::active)
    }
}

#[cfg(test)]
#[path = "contention_tests.rs"]
mod tests;
