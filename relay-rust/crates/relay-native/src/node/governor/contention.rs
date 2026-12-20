use super::{PrioritySpan, TICK, pacing::CATCH_UP_WINDOW};
use std::time::{Duration, SystemTime, UNIX_EPOCH};
use tokio::time::Instant;
use windshare_relay_access::{AccountId, Issuer, Principal, entitlement::Class};

#[path = "episode.rs"]
mod episode;
use episode::{Claim, Episode, Output, QUIET_PERIOD};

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

/// Backlogged nodes normally wake on each refill. A slow but regular pump
/// can still rotate accounts. Missing its cadence beyond the pacer's catch-up
/// budget cuts the interval, independently of the burst qualification rule.
#[derive(Clone, Copy)]
struct Observation {
    at: Instant,
    cadence: Duration,
}

impl Observation {
    fn covers(self, now: Instant) -> bool {
        let elapsed = now.duration_since(self.at);
        elapsed < QUIET_PERIOD && elapsed <= self.cadence + CATCH_UP_WINDOW
    }

    fn resume(self, now: Instant) -> Self {
        let elapsed = now.duration_since(self.at);
        // A wake inside a tick cannot redefine the pump's cadence. Relearn
        // a slower regular interval without ever bridging the first missed one.
        let cadence = if elapsed < TICK {
            self.cadence
        } else if elapsed >= QUIET_PERIOD {
            TICK
        } else {
            elapsed
        };
        Self { at: now, cadence }
    }
}

#[derive(Clone, Copy, Default)]
enum ContentionWindow {
    #[default]
    Idle,
    Saturated(Observation),
    Handoff {
        until: Instant,
        credit_floor: Option<u64>,
    },
}

impl ContentionWindow {
    fn next(self, pressure: Pressure, now: Instant, interval: Duration) -> Self {
        if let Pressure::Refill { remaining_bytes } = pressure {
            // Draining a late refill can take several socket handoffs. A new
            // low means grants are outpacing replenishment. Repeated wakes or
            // writes at spare capacity cannot keep renewing the window.
            let draining = match self {
                Self::Idle => false,
                Self::Saturated(observed) => observed.covers(now),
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
            (Self::Saturated(last), Pressure::Saturated) => Self::Saturated(last.resume(now)),
            (_, Pressure::Saturated) => Self::Saturated(Observation {
                at: now,
                cadence: interval,
            }),
            (_, Pressure::Idle) => Self::Idle,
            (Self::Saturated(observed), _) if now < observed.at + TICK => Self::Handoff {
                until: observed.at + TICK,
                credit_floor: None,
            },
            (Self::Handoff { until, .. }, _) if now < until => self,
            _ => Self::Idle,
        }
    }

    fn confirmed_until(self, now: Instant) -> Instant {
        match self {
            Self::Saturated(observed) if !observed.covers(now) => observed.at + TICK,
            Self::Handoff { until, .. } => until.min(now),
            Self::Idle | Self::Saturated(_) => now,
        }
    }
}

#[derive(Default)]
pub(super) struct Episodes {
    interval: Duration,
    anchor: Option<Sample>,
    current: Option<Sample>,
    latest: Option<Instant>,
    previous: Option<Instant>,
    window: ContentionWindow,
    accounts: Vec<(AccountId, Episode)>,
}

impl Episodes {
    pub(super) fn new(interval: Duration) -> Self {
        Self {
            interval,
            ..Self::default()
        }
    }

    pub(super) fn needs_candidates(&self, pressure: Pressure, now: Instant) -> bool {
        pressure == Pressure::Saturated
            || !matches!(
                self.window.next(pressure, now, self.interval),
                ContentionWindow::Idle
            )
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

    pub(super) const fn competing(&self) -> bool {
        !matches!(self.window, ContentionWindow::Idle)
    }

    pub(super) fn accepts(&self, issued: Instant) -> bool {
        self.competing()
            && self
                .current
                .is_some_and(|at| at.monotonic.duration_since(issued) < TICK)
    }

    pub(super) fn claim(
        &mut self,
        issued: Instant,
        account: Option<AccountId>,
        backlogged: bool,
        emitted: &mut Vec<PrioritySpan>,
        debit: impl FnMut(PrioritySpan, &mut Vec<PrioritySpan>),
    ) {
        // Only claimed public work proves that the node rotated. A whole
        // refill counts as one turn regardless of the number of destinations.
        if self.latest.is_none_or(|last| issued > last) {
            self.previous = self.latest.replace(issued);
        }
        let Some(id) = account else { return };
        let Ok(index) = self.accounts.binary_search_by_key(&id, |entry| entry.0) else {
            return;
        };
        let at = self
            .current
            .expect("claim follows a scheduling observation");
        // A drained lane can bridge to its next claim, but cannot spend
        // the gap merely because another writer woke the scheduler.
        let claim = Claim {
            issued,
            previous: self.previous.filter(|last| *last < issued),
            handoff_end: if backlogged {
                at.monotonic + TICK
            } else {
                at.monotonic
            },
        };
        self.accounts[index].1.confirm(
            id,
            at,
            at.monotonic,
            Some(claim),
            &mut Output { emitted, debit },
        );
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
        self.current = Some(at);
        let end = self.window.confirmed_until(at.monotonic);
        self.window = if accounts.is_empty() {
            ContentionWindow::Idle
        } else {
            self.window.next(pressure, at.monotonic, self.interval)
        };
        let mut output = Output { emitted, debit };
        let mut matched = 0;
        let mut remaining = accounts;
        self.accounts.retain_mut(|(id, episode)| {
            let participating = take_account(&mut remaining, id);
            matched += usize::from(participating);
            let competing = participating
                && match self.window {
                    ContentionWindow::Saturated(_) => true,
                    ContentionWindow::Handoff { .. } => episode.active(),
                    ContentionWindow::Idle => false,
                };
            episode.observe(*id, at, end, competing, &mut output)
        });
        if matched < accounts.len() && matches!(self.window, ContentionWindow::Saturated(_)) {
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
        let end = self.window.confirmed_until(at.monotonic);
        let mut output = Output { emitted, debit };
        for (account, episode) in &mut self.accounts {
            episode.confirm(*account, at, end, None, &mut output);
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
                at.monotonic,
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
