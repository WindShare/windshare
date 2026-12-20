use super::{PrioritySpan, TICK, pacing::CATCH_UP_WINDOW};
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
        deadline: Instant,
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
                Self::Saturated { deadline, .. } => now <= deadline,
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

    fn confirmed_until(self, now: Instant) -> Instant {
        match self {
            Self::Saturated { at, deadline } if now > deadline => at + TICK,
            Self::Handoff { until, .. } => until.min(now),
            Self::Saturated { .. } => now,
        }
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
    observation_budget: Duration,
    anchor: Option<Sample>,
    rotation: Option<Rotation>,
    accounts: Vec<(AccountId, Episode)>,
}

impl Episodes {
    pub(super) fn new(pump_interval: Duration) -> Self {
        Self {
            // Never infer the expected pump period from a missed observation.
            // That would let one outage authorize billing the next one.
            observation_budget: pump_interval + CATCH_UP_WINDOW,
            ..Self::default()
        }
    }

    fn next_window(&self, pressure: Pressure, now: Instant) -> Option<ContentionWindow> {
        match pressure {
            Pressure::Idle => None,
            Pressure::Saturated => Some(ContentionWindow::Saturated {
                at: now,
                deadline: now + self.observation_budget,
            }),
            Pressure::Refill { .. } | Pressure::Handoff => {
                self.rotation.as_ref()?.window.handoff(pressure, now)
            }
        }
    }

    pub(super) fn needs_candidates(&self, pressure: Pressure, now: Instant) -> bool {
        pressure == Pressure::Saturated || self.next_window(pressure, now).is_some()
    }

    fn confirmed_until(&self, now: Instant) -> Instant {
        self.rotation
            .as_ref()
            .map_or(now, |r| r.window.confirmed_until(now))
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
