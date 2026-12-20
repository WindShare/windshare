use super::{
    PrioritySpan, TICK,
    handoff::Turn,
    pacing::{CATCH_UP_WINDOW, CreditWait},
};
use std::time::{Duration, SystemTime, UNIX_EPOCH};
use tokio::time::Instant;
use windshare_relay_access::{AccountId, Issuer, Principal, entitlement::Class};

#[path = "episode.rs"]
mod episode;
use episode::{Claim, Episode, Output};

const QUALIFY_MS: u64 = 150;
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
    Waiting(CreditWait),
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

// Candidates and active episodes both use ascending account order.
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

/// Saturation establishes a contest. A socket handoff can only extend one,
/// and must show new progress before it can extend it again.
#[derive(Clone, Copy)]
enum ContentionWindow {
    Saturated {
        at: Instant,
        wait: Option<CreditWait>,
    },
    Handoff {
        until: Instant,
        credit_floor: Option<u64>,
    },
}

impl ContentionWindow {
    fn handoff(self, pressure: Pressure, now: Instant) -> Option<Self> {
        if let Pressure::Refill { remaining_bytes } = pressure {
            // Draining a late refill can take several socket handoffs. A new
            // low means grants are outpacing replenishment. Repeated wakes or
            // writes at spare capacity cannot keep renewing the window.
            let draining = match self {
                Self::Saturated { .. } => true,
                Self::Handoff {
                    until,
                    credit_floor,
                } => now <= until && credit_floor.is_none_or(|floor| remaining_bytes < floor),
            };
            if draining {
                return Some(Self::Handoff {
                    until: now + TICK,
                    credit_floor: Some(remaining_bytes),
                });
            }
        }
        match self {
            Self::Saturated { at, .. } if now < at + TICK => Some(Self::Handoff {
                until: at + TICK,
                credit_floor: None,
            }),
            Self::Handoff { until, .. } if now < until => Some(self),
            _ => None,
        }
    }
}

/// The lifetime of the current contest is independent of the order in
/// which its public turns are claimed.
struct Contest {
    since: Instant,
    at: Sample,
    window: ContentionWindow,
}

#[derive(Default)]
pub(super) struct Episodes {
    pump_interval: Duration,
    anchor: Option<Sample>,
    contest: Option<Contest>,
    accounts: Vec<(AccountId, Episode)>,
}

impl Episodes {
    pub(super) fn new(pump_interval: Duration) -> Self {
        Self {
            pump_interval,
            ..Self::default()
        }
    }

    fn observation_budget(&self) -> Duration {
        self.pump_interval + CATCH_UP_WINDOW
    }

    fn next_window(&self, pressure: Pressure, now: Instant) -> Option<ContentionWindow> {
        match pressure {
            Pressure::Idle => None,
            Pressure::Saturated => Some(ContentionWindow::Saturated {
                at: now,
                wait: None,
            }),
            Pressure::Waiting(wait) => Some(ContentionWindow::Saturated {
                at: now,
                wait: Some(wait),
            }),
            Pressure::Refill { .. } | Pressure::Handoff => {
                let window = self.contest.as_ref()?.window;
                if self.confirmed_until(now) < now {
                    return None;
                }
                window.handoff(pressure, now)
            }
        }
    }

    pub(super) fn needs_candidates(&self, pressure: Pressure, now: Instant) -> bool {
        matches!(pressure, Pressure::Saturated | Pressure::Waiting(_))
            || self.next_window(pressure, now).is_some()
    }

    fn confirmed_until(&self, now: Instant) -> Instant {
        match self.contest.as_ref().map(|r| r.window) {
            Some(ContentionWindow::Saturated { at, wait }) => {
                let elapsed = now.duration_since(at);
                // A missed wake can be harmless while a frame is earning
                // credit. Once overdue, no past sequence of polls can justify it.
                if elapsed <= self.observation_budget()
                    || wait.is_some_and(|debt| debt.covers_pump(elapsed, self.pump_interval))
                {
                    now
                } else {
                    at + TICK
                }
            }
            Some(ContentionWindow::Handoff { until, .. }) => now.min(until),
            None => now,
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

    pub(super) const fn is_empty(&self) -> bool {
        self.accounts.is_empty() && self.contest.is_none()
    }

    pub(super) const fn competing(&self) -> bool {
        self.contest.is_some()
    }

    pub(super) fn claim(
        &mut self,
        turn: Turn,
        account: Option<AccountId>,
        backlogged: bool,
        emitted: &mut Vec<PrioritySpan>,
        debit: impl FnMut(PrioritySpan, &mut Vec<PrioritySpan>),
    ) -> Option<Instant> {
        let contest = self.contest.as_ref()?;
        if turn.issued < contest.since {
            return None;
        }
        let at = contest.at;
        // A drained lane can bridge to its next claim, but cannot spend
        // the gap merely because another writer woke the scheduler.
        let handoff_end = if backlogged {
            at.monotonic + TICK
        } else {
            at.monotonic
        };
        if let Some(id) = account
            && let Ok(index) = self.accounts.binary_search_by_key(&id, |entry| entry.0)
        {
            self.accounts[index].1.claim(
                id,
                at,
                Claim { turn, handoff_end },
                &mut Output { emitted, debit },
            );
        }
        Some(handoff_end)
    }

    fn advance(&mut self, at: Sample, window: Option<ContentionWindow>) -> Instant {
        let end = self.confirmed_until(at.monotonic);
        self.contest = window.map(|window| {
            let since = match &self.contest {
                Some(active) if end == at.monotonic => active.since,
                _ => at.monotonic,
            };
            Contest { since, at, window }
        });
        end
    }

    pub(super) fn schedule(
        &mut self,
        at: Sample,
        pressure: Pressure,
        accounts: &[AccountId],
        emitted: &mut Vec<PrioritySpan>,
        debit: impl FnMut(PrioritySpan, &mut Vec<PrioritySpan>),
    ) {
        let at = self.project(at);
        let window = if accounts.is_empty() {
            None
        } else {
            self.next_window(pressure, at.monotonic)
        };
        let end = self.advance(at, window);
        let mut output = Output { emitted, debit };
        let mut matched = 0;
        let mut remaining = accounts;
        self.accounts.retain_mut(|(id, episode)| {
            let participating = take_account(&mut remaining, id);
            matched += usize::from(participating);
            let competing = participating
                && match window {
                    Some(ContentionWindow::Saturated { .. }) => true,
                    Some(ContentionWindow::Handoff { .. }) => episode.active(),
                    None => false,
                };
            episode.observe(*id, at, end, competing, &mut output)
        });
        if matched < accounts.len() && matches!(window, Some(ContentionWindow::Saturated { .. })) {
            // Search the sorted prefix only. The candidates are already unique.
            let known = self.accounts.len();
            for &account in accounts {
                if self.accounts[..known]
                    .binary_search_by_key(&account, |entry| entry.0)
                    .is_err()
                {
                    self.accounts.push((account, Episode::start(at.monotonic)));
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
        let end = self.confirmed_until(at.monotonic);
        let mut output = Output { emitted, debit };
        for (account, episode) in &mut self.accounts {
            episode.finish_handoff(*account, at, end, &mut output);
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
        self.schedule(at, pressure, served, &mut spans, PrioritySpan::append);
        for id in served {
            self.claim(
                Turn::first(at.monotonic),
                Some(*id),
                true,
                &mut spans,
                PrioritySpan::append,
            );
        }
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

#[cfg(test)]
#[path = "observation_tests.rs"]
mod observation_tests;
