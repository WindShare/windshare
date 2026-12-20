use super::{
    PrioritySpan, TICK,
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

/// Only independent observations can establish a slow rhythm. In particular,
/// a wake that found overdue credit cannot authorize the next late wake.
#[derive(Default)]
enum Cadence {
    #[default]
    Unknown,
    Sample(Duration),
    Regular(Duration),
}

impl Cadence {
    fn covers(&self, elapsed: Duration) -> bool {
        matches!(self, Self::Regular(period) if elapsed.abs_diff(*period) <= TICK)
    }

    fn observe(&mut self, previous: &Rotation, elapsed: Duration, budget: Duration) {
        if elapsed.is_zero() {
            return;
        }
        if elapsed <= budget || elapsed >= episode::QUIET_PERIOD {
            *self = Self::Unknown;
            return;
        }
        let supported = match previous.window {
            // A writable frame still waiting for credit could not have been
            // sent earlier. During a socket handoff only real claims count.
            ContentionWindow::Saturated {
                wait: Some(wait), ..
            } => wait.covers(elapsed),
            ContentionWindow::Saturated { wait: None, at } => previous.latest == Some(at),
            ContentionWindow::Handoff { .. } => false,
        };
        *self = match self {
            _ if !supported => Self::Unknown,
            Self::Sample(period) | Self::Regular(period) if elapsed.abs_diff(*period) <= TICK => {
                Self::Regular(*period)
            }
            _ => Self::Sample(elapsed),
        };
    }
}

/// Reservations only become public turns when claimed. A delayed actor can
/// confirm its own contest, never one that began after its reservation.
struct Rotation {
    since: Instant,
    at: Sample,
    window: ContentionWindow,
    latest: Option<Instant>,
    previous: Option<Instant>,
}

impl Rotation {
    fn record(&mut self, issued: Instant) -> Option<Instant> {
        // Claims for the same refill share a predecessor regardless of wake order.
        if self.latest.is_none_or(|last| issued > last) {
            self.previous = self.latest.replace(issued);
        }
        self.previous.filter(|last| *last < issued)
    }
}

#[derive(Default)]
pub(super) struct Episodes {
    pump_interval: Duration,
    cadence: Cadence,
    anchor: Option<Sample>,
    rotation: Option<Rotation>,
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
                let window = self.rotation.as_ref()?.window;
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
        match self.rotation.as_ref().map(|r| r.window) {
            Some(ContentionWindow::Saturated { at, wait }) => {
                let elapsed = now.duration_since(at);
                // A frame that became affordable during the last pump interval
                // can first be served on this wake. Only the exact credit wait
                // may establish a slower cadence for subsequent turns.
                if elapsed <= self.observation_budget()
                    || wait
                        .is_some_and(|debt| debt.covers(elapsed.saturating_sub(self.pump_interval)))
                    || self.cadence.covers(elapsed)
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
        self.accounts.is_empty() && self.rotation.is_none()
    }

    pub(super) const fn competing(&self) -> bool {
        self.rotation.is_some()
    }

    pub(super) fn claim(
        &mut self,
        issued: Instant,
        account: Option<AccountId>,
        backlogged: bool,
        emitted: &mut Vec<PrioritySpan>,
        debit: impl FnMut(PrioritySpan, &mut Vec<PrioritySpan>),
    ) -> bool {
        let Some(rotation) = &mut self.rotation else {
            return false;
        };
        if issued < rotation.since {
            return false;
        }
        let previous = rotation.record(issued);
        let Some(id) = account else { return true };
        let Ok(index) = self.accounts.binary_search_by_key(&id, |entry| entry.0) else {
            return true;
        };
        let at = rotation.at;
        // A drained lane can bridge to its next claim, but cannot spend
        // the gap merely because another writer woke the scheduler.
        let claim = Claim {
            issued,
            previous,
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
        true
    }

    fn advance(&mut self, at: Sample, window: Option<ContentionWindow>) -> Instant {
        let end = self.confirmed_until(at.monotonic);
        if let (Some(previous), Some(ContentionWindow::Saturated { .. })) = (&self.rotation, window)
        {
            let elapsed = at.monotonic.duration_since(previous.at.monotonic);
            self.cadence
                .observe(previous, elapsed, self.observation_budget());
        } else {
            self.cadence = Cadence::Unknown;
        }
        match (&mut self.rotation, window) {
            (_, None) => self.rotation = None,
            (Some(rotation), Some(next)) if end == at.monotonic => {
                rotation.at = at;
                rotation.window = next;
            }
            (_, Some(window)) => {
                self.rotation = Some(Rotation {
                    since: at.monotonic,
                    at,
                    window,
                    latest: None,
                    previous: None,
                });
            }
        }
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

#[cfg(test)]
#[path = "observation_tests.rs"]
mod observation_tests;
