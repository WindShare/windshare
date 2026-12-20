use super::{PrioritySpan, TICK};
use std::time::{Duration, SystemTime, UNIX_EPOCH};
use tokio::time::Instant;
use windshare_relay_access::{AccountId, Attribution, Issuer, Principal, entitlement::Class};

#[path = "episode.rs"]
mod episode;
use episode::{Episode, Output, Turn};

// A backlogged scheduler keeps sampling even during long account rotations.
// An entire qualification period with no observation cannot prove service.
const QUALIFY_MS: u64 = 150;
const OBSERVATION_TIMEOUT: Duration = Duration::from_millis(QUALIFY_MS);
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
    Refill { remaining_bytes: u64 },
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

    pub(super) const fn handoff(&self, remaining_bytes: u64) -> Pressure {
        if self.public {
            Pressure::Refill { remaining_bytes }
        } else {
            Pressure::Handoff
        }
    }

    pub(super) fn finish(&mut self, contenders: &[AccountId]) -> PublicTurn<'_> {
        // Dropping the last competitor may immediately unblock a grant. That
        // uncontested grant cannot retrospectively turn queueing into service.
        if !self.public || contenders.is_empty() {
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

// Candidates, grants and active episodes all use ascending account order.
// Consume each ID once, even when a refill serves many accounts at once.
fn take_account(remaining: &mut &[AccountId], id: &AccountId) -> bool {
    while remaining.first().is_some_and(|next| next < id) {
        *remaining = &remaining[1..];
    }
    if remaining.first() != Some(id) {
        return false;
    }
    *remaining = &remaining[1..];
    true
}

impl PublicTurn<'_> {
    fn take(&mut self, id: &AccountId) -> Turn {
        let Self::Granted(grants) = self else {
            return Turn::Waiting;
        };
        if take_account(grants, id) {
            Turn::Granted
        } else {
            Turn::Peer
        }
    }
}

#[derive(Clone, Copy, Default)]
enum ContentionWindow {
    #[default]
    Idle,
    Saturated {
        observed: Instant,
    },
    Handoff {
        until: Instant,
        credit_floor: Option<u64>,
    },
}

impl ContentionWindow {
    fn next(self, pressure: Pressure, now: Instant) -> Self {
        if let Pressure::Refill { remaining_bytes } = pressure {
            // Draining a late refill can take several socket handoffs. A new
            // low means grants are outpacing replenishment. Repeated wakes or
            // writes at spare capacity cannot keep renewing the window.
            let draining = match self {
                Self::Idle => false,
                Self::Saturated { observed } => now.duration_since(observed) < OBSERVATION_TIMEOUT,
                Self::Handoff {
                    until,
                    credit_floor,
                } => now <= until && credit_floor.is_none_or(|floor| remaining_bytes < floor),
            };
            if draining {
                return Self::Handoff {
                    until: now + TICK,
                    credit_floor: Some(remaining_bytes),
                };
            }
        }
        match (self, pressure) {
            (_, Pressure::Saturated) => Self::Saturated { observed: now },
            (_, Pressure::Idle) => Self::Idle,
            (Self::Saturated { observed }, _) if now < observed + TICK => Self::Handoff {
                until: observed + TICK,
                credit_floor: None,
            },
            (Self::Handoff { until, .. }, _) if now < until => self,
            _ => Self::Idle,
        }
    }

    fn confirmed_until(self, now: Instant) -> Instant {
        match self {
            Self::Saturated { observed } if now.duration_since(observed) >= OBSERVATION_TIMEOUT => {
                observed + TICK
            }
            Self::Handoff { until, .. } => until.min(now),
            Self::Idle | Self::Saturated { .. } => now,
        }
    }
}

#[derive(Default)]
pub(super) struct Episodes {
    anchor: Option<Sample>,
    window: ContentionWindow,
    accounts: Vec<(AccountId, Episode)>,
}

impl Episodes {
    pub(super) fn needs_candidates(&self, pressure: Pressure, now: Instant) -> bool {
        !matches!(self.window.next(pressure, now), ContentionWindow::Idle)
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
        emitted: &mut Vec<PrioritySpan>,
        debit: impl FnMut(PrioritySpan, &mut Vec<PrioritySpan>),
    ) {
        let at = self.project(at);
        let end = self.window.confirmed_until(at.monotonic);
        self.window = if accounts.is_empty() {
            ContentionWindow::Idle
        } else {
            self.window.next(pressure, at.monotonic)
        };
        let mut output = Output { emitted, debit };
        let mut matched = 0;
        let mut remaining = accounts;
        let mut grants = turn;
        self.accounts.retain_mut(|(id, episode)| {
            let participating = take_account(&mut remaining, id);
            matched += usize::from(participating);
            let competing = participating
                && match self.window {
                    ContentionWindow::Saturated { .. } => true,
                    ContentionWindow::Handoff { .. } => episode.active(),
                    ContentionWindow::Idle => false,
                };
            episode.observe(*id, at, end, grants.take(id), competing, &mut output)
        });
        if matched < accounts.len() && matches!(self.window, ContentionWindow::Saturated { .. }) {
            // Search the sorted prefix only. The candidates are already unique.
            let known = self.accounts.len();
            let mut grants = turn;
            for &account in accounts {
                if self.accounts[..known]
                    .binary_search_by_key(&account, |entry| entry.0)
                    .is_err()
                {
                    self.accounts
                        .push((account, Episode::start(at.monotonic, grants.take(&account))));
                }
            }
            self.accounts.sort_unstable_by_key(|entry| entry.0);
        }
    }

    pub(super) fn checkpoint(
        &mut self,
        at: Sample,
        emitted: &mut Vec<PrioritySpan>,
        debit: impl FnMut(PrioritySpan, &mut Vec<PrioritySpan>),
    ) {
        let at = self.project(at);
        let end = self.window.confirmed_until(at.monotonic);
        let mut output = Output { emitted, debit };
        for (account, episode) in &mut self.accounts {
            episode.confirm(*account, at, end, Turn::Waiting, &mut output);
            episode.publish(output.emitted);
        }
    }

    #[cfg(test)]
    pub(super) fn observe(
        &mut self,
        at: Sample,
        pressure: Pressure,
        served: &[AccountId],
    ) -> Vec<PrioritySpan> {
        let mut spans = Vec::new();
        self.schedule(
            at,
            pressure,
            served,
            PublicTurn::Granted(served),
            &mut spans,
            PrioritySpan::append,
        );
        spans
    }

    #[cfg(test)]
    pub(super) fn is_active(&self, account: AccountId) -> bool {
        self.accounts
            .iter()
            .any(|(id, e)| *id == account && e.active())
    }
}

#[cfg(test)]
#[path = "contention_tests.rs"]
mod tests;
