use super::{PrioritySpan, TICK, pacing::CATCH_UP_WINDOW};
use std::time::{Duration, SystemTime, UNIX_EPOCH};
use tokio::time::Instant;
use windshare_relay_access::{AccountId, Issuer, Principal, entitlement::Class};

const QUALIFY_MS: u64 = 150;
// One quiet second separates unrelated spikes, independent of UTC second boundaries.
const QUIET_PERIOD: Duration = Duration::from_secs(1);
// Amortize publication of continuous service into the pending queue.
const PUBLISH_MS: u64 = 1_000;
// A descheduled process cannot vouch for contention while its scheduler was stopped.
// Match one pump interval plus the pacer's catch-up budget (5 ms + 25 ms).
const MAX_STEP: Duration = Duration::from_millis(30);
const _: () = assert!(MAX_STEP.as_millis() == TICK.as_millis() + CATCH_UP_WINDOW.as_millis());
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

/// Saturation establishes a contest; a socket handoff can only bridge it for one tick.
#[derive(Clone, Copy)]
enum ContentionWindow {
    Saturated { at: Instant },
    Handoff { until: Instant },
}

struct Contest {
    since: Instant,
    at: Sample,
    window: ContentionWindow,
}

enum AccountService {
    Waiting,
    Serving {
        through: Instant,
        handoff_end: Instant,
    },
}

#[derive(Default)]
struct Burst {
    last_service: Option<Instant>,
    qualified: bool,
    remainder: Duration,
    pending_ms: u64,
    pending: Vec<PrioritySpan>,
}

struct Output<'a, F> {
    emitted: &'a mut Vec<PrioritySpan>,
    debit: F,
}

impl Burst {
    fn expired(&self, now: Instant) -> bool {
        self.last_service
            .is_none_or(|last| now.saturating_duration_since(last) >= QUIET_PERIOD)
    }

    fn record(
        &mut self,
        account: AccountId,
        at: Sample,
        start: Instant,
        end: Instant,
        output: &mut Output<'_, impl FnMut(PrioritySpan, &mut Vec<PrioritySpan>)>,
    ) {
        if let Some(last) = self.last_service
            && last != start
            && self.expired(start)
        {
            self.publish(output.emitted);
            *self = Self::default();
        }
        self.last_service = Some(self.last_service.map_or(end, |last| last.max(end)));
        let wall_end = if end == at.monotonic {
            at.utc
        } else {
            at.utc
                .saturating_sub(at.monotonic.saturating_duration_since(end))
        };
        let total = self.remainder + (end - start).min(wall_end);
        if total < Duration::from_millis(1) {
            self.remainder = total;
            return;
        }
        let millis = u64::try_from(total.as_millis()).expect("bounded service interval");
        self.remainder = total.saturating_sub(Duration::from_millis(millis));
        // Carry fractional service across wakes without rounding both endpoints.
        let end_ms = u64::try_from(
            wall_end
                .saturating_sub(self.remainder)
                .as_nanos()
                .div_ceil(Duration::from_millis(1).as_nanos()),
        )
        .unwrap_or(u64::MAX);
        let span = PrioritySpan {
            account,
            start_ms: end_ms.saturating_sub(millis),
            end_ms,
        };
        self.pending_ms += millis;
        if self.qualified {
            (output.debit)(span, &mut self.pending);
        } else {
            span.append(&mut self.pending);
            if self.pending_ms >= QUALIFY_MS {
                self.qualified = true;
                for queued in self.pending.drain(..) {
                    (output.debit)(queued, output.emitted);
                }
                self.pending_ms = 0;
            }
        }
    }

    fn publish(&mut self, emitted: &mut Vec<PrioritySpan>) {
        if self.qualified {
            emitted.append(&mut self.pending);
            self.pending_ms = 0;
        }
    }
}

#[derive(Default)]
struct Episode {
    service: Option<AccountService>,
    burst: Burst,
}

impl Episode {
    fn start() -> Self {
        Self {
            service: Some(AccountService::Waiting),
            burst: Burst::default(),
        }
    }

    const fn active(&self) -> bool {
        self.service.is_some()
    }

    fn claim(
        &mut self,
        account: AccountId,
        at: Sample,
        handoff_end: Instant,
        output: &mut Output<'_, impl FnMut(PrioritySpan, &mut Vec<PrioritySpan>)>,
    ) {
        let now = at.monotonic;
        match &mut self.service {
            Some(AccountService::Waiting) => {
                // Start metering once the account actually claims a permit;
                // pre-claim queueing and unclaimed reservations stay free.
                self.service = Some(AccountService::Serving {
                    through: now,
                    handoff_end,
                });
            }
            Some(AccountService::Serving {
                through,
                handoff_end: prev_handoff,
            }) => {
                if now > *through {
                    *prev_handoff = handoff_end;
                    let from = std::mem::replace(through, now);
                    self.burst.record(account, at, from, now, output);
                } else {
                    *prev_handoff = (*prev_handoff).max(handoff_end);
                }
            }
            None => {}
        }
    }

    fn finish_handoff(
        &mut self,
        account: AccountId,
        at: Sample,
        end: Instant,
        output: &mut Output<'_, impl FnMut(PrioritySpan, &mut Vec<PrioritySpan>)>,
    ) {
        if let Some(AccountService::Serving {
            through,
            handoff_end,
        }) = &mut self.service
        {
            let confirmed = end.min(*handoff_end);
            if confirmed > *through {
                let from = std::mem::replace(through, confirmed);
                self.burst.record(account, at, from, confirmed, output);
            }
        }
    }

    fn observe(
        &mut self,
        account: AccountId,
        at: Sample,
        end: Instant,
        competing: bool,
        output: &mut Output<'_, impl FnMut(PrioritySpan, &mut Vec<PrioritySpan>)>,
    ) -> bool {
        let now = at.monotonic;
        self.finish_handoff(account, at, end, output);
        // Only a scheduling observation can break a rotation; a step beyond
        // MAX_STEP indicates a stalled scheduler and stops the clock.
        if end < now {
            self.service = None;
        }
        if competing {
            self.service.get_or_insert(AccountService::Waiting);
        } else {
            self.service = None;
        }
        if !competing || self.burst.pending_ms >= PUBLISH_MS {
            self.burst.publish(output.emitted);
        }
        competing || !self.burst.expired(now)
    }
}

#[derive(Default)]
pub(super) struct Episodes {
    anchor: Option<Sample>,
    contest: Option<Contest>,
    accounts: Vec<(AccountId, Episode)>,
}

impl Episodes {
    fn next_window(&self, pressure: Pressure, now: Instant) -> Option<ContentionWindow> {
        match pressure {
            Pressure::Idle => None,
            Pressure::Saturated => Some(ContentionWindow::Saturated { at: now }),
            Pressure::Handoff => {
                let window = self.contest.as_ref()?.window;
                if self.confirmed_until(now) < now {
                    return None;
                }
                match window {
                    // Grant one non-renewable TICK from the refill/handoff moment
                    // so saturated writers can drain a freshly refilled tick through
                    // bounded socket write windows without dropping the contest.
                    ContentionWindow::Saturated { .. } => {
                        Some(ContentionWindow::Handoff { until: now + TICK })
                    }
                    ContentionWindow::Handoff { until } if now < until => Some(window),
                    ContentionWindow::Handoff { .. } => None,
                }
            }
        }
    }

    pub(super) fn needs_candidates(&self, pressure: Pressure, now: Instant) -> bool {
        pressure == Pressure::Saturated || self.next_window(pressure, now).is_some()
    }

    fn confirmed_until(&self, now: Instant) -> Instant {
        match self.contest.as_ref().map(|r| r.window) {
            Some(ContentionWindow::Saturated { at }) => {
                if now.duration_since(at) <= MAX_STEP {
                    now
                } else {
                    at + TICK
                }
            }
            Some(ContentionWindow::Handoff { until }) => now.min(until),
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

    /// Confirm an account's service upon claiming a permit within the active contest.
    /// Returns the contest timestamp when the claim belongs to the current contest.
    pub(super) fn claim(
        &mut self,
        issued: Instant,
        account: Option<AccountId>,
        backlogged: bool,
        emitted: &mut Vec<PrioritySpan>,
        debit: impl FnMut(PrioritySpan, &mut Vec<PrioritySpan>),
    ) -> Option<Instant> {
        let contest = self.contest.as_ref()?;
        if issued < contest.since {
            return None;
        }
        let at = contest.at;
        // A drained lane may stay eligible for a short socket handoff, but
        // cannot bill grace time unless it actually resumes and claims again.
        let handoff_end = if backlogged {
            at.monotonic + TICK
        } else {
            at.monotonic
        };
        if let Some(id) = account
            && let Ok(index) = self.accounts.binary_search_by_key(&id, |entry| entry.0)
        {
            self.accounts[index]
                .1
                .claim(id, at, handoff_end, &mut Output { emitted, debit });
        }
        Some(at.monotonic)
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
                    self.accounts.push((account, Episode::start()));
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
            episode.burst.publish(output.emitted);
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
