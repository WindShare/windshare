use super::{PrioritySpan, TICK};
use std::{
    collections::BTreeMap,
    time::{Duration, SystemTime, UNIX_EPOCH},
};
use tokio::time::Instant;
use windshare_relay_access::{AccountId, Attribution, Issuer, Principal, entitlement::Class};

#[path = "episode.rs"]
mod episode;
use episode::{Episode, Output, Turn};

// After an unobserved outage, fresh grants cannot attest to earlier competition.
const OBSERVATION_TIMEOUT: Duration = Duration::from_secs(1);
// Ignore wall-clock read jitter when projecting adjacent monotonic intervals.
const CLOCK_DRIFT_TOLERANCE: Duration = Duration::from_millis(25);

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

// Even a turn that serves only Standard or Lowest is evidence that a
// backlogged Priority account is rotating through a working public queue.
#[derive(Default)]
pub(super) struct Grants {
    public: bool,
    priority: Vec<AccountId>,
}

impl Grants {
    pub(super) fn clear(&mut self) {
        self.public = false;
        self.priority.clear();
    }

    pub(super) fn record(&mut self, class: Class, attribution: Attribution, reporting: Issuer) {
        self.public |= class != Class::Owner;
        if class == Class::Priority
            && let Attribution::Account {
                issuer, account, ..
            } = attribution
            && issuer == reporting
        {
            self.priority.push(account);
        }
    }

    pub(super) fn finish(&mut self) -> PublicTurn<'_> {
        if !self.public {
            return PublicTurn::Waiting;
        }
        self.priority.sort_unstable();
        self.priority.dedup();
        PublicTurn::Granted(&self.priority)
    }
}

#[derive(Clone, Copy)]
pub(super) enum PublicTurn<'a> {
    Waiting,
    Granted(&'a [AccountId]),
}

impl PublicTurn<'_> {
    fn for_account(self, account: AccountId) -> Turn {
        match self {
            Self::Waiting => Turn::Waiting,
            Self::Granted(accounts) if accounts.binary_search(&account).is_ok() => Turn::Granted,
            Self::Granted(_) => Turn::Peer,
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

    fn confirmed_until(&self, now: Instant) -> Instant {
        if let Some(last) = self.last_saturated
            && now.duration_since(last) >= OBSERVATION_TIMEOUT
        {
            return last + TICK;
        }
        self.handoff_until.map_or(now, |deadline| deadline.min(now))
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
        if utc.abs_diff(at.utc) <= CLOCK_DRIFT_TOLERANCE {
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
        turn: PublicTurn<'_>,
        debit: impl FnMut(PrioritySpan, &mut Vec<PrioritySpan>),
    ) -> Vec<PrioritySpan> {
        let at = self.project(at);
        let end = self.confirmed_until(at.monotonic);
        self.handoff_until = None;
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
            let service = turn.for_account(account);
            episode.confirm(account, at, end, service, &mut output);
            let competing = match pressure {
                Pressure::Saturated => true,
                Pressure::Handoff => self.handoff_until.is_some() && episode.active(),
                Pressure::Idle => false,
            } && accounts.binary_search(&account).is_ok();
            episode.update(at.monotonic, competing, service, &mut output.emitted)
        });
        if pressure == Pressure::Saturated {
            for &account in accounts {
                self.accounts
                    .entry(account)
                    .or_insert_with(|| Episode::start(at.monotonic, turn.for_account(account)));
            }
        }
        output.emitted
    }

    pub(super) fn checkpoint(
        &mut self,
        at: Sample,
        debit: impl FnMut(PrioritySpan, &mut Vec<PrioritySpan>),
    ) -> Vec<PrioritySpan> {
        let at = self.project(at);
        let end = self.confirmed_until(at.monotonic);
        let mut output = Output {
            emitted: Vec::new(),
            debit,
        };
        for (&account, episode) in &mut self.accounts {
            episode.confirm(account, at, end, Turn::Waiting, &mut output);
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
            PublicTurn::Granted(served),
            PrioritySpan::append,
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
