use super::{PrioritySpan, TICK, limits::Limits};
use std::{
    collections::BTreeMap,
    time::{Duration, SystemTime, UNIX_EPOCH},
};
use tokio::time::Instant;
use windshare_relay_access::{AccountId, Issuer, Principal, entitlement::Class};

// One quiet second separates unrelated spikes, independent of UTC second boundaries.
const QUIET_PERIOD: Duration = Duration::from_secs(1);
const QUALIFY_MS: u64 = 150;
// Amortize handoff of continuous service. Reports always drain the qualified tail.
const PUBLISH_MS: u64 = 1_000;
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

#[derive(Clone, Copy, PartialEq, Eq)]
enum Service {
    Quiet,
    Waiting,
    Granted(Instant),
}

struct AccountEpisode {
    service: Service,
    last_active: Instant,
    qualified: bool,
    remainder: Duration,
    pending_ms: u64,
    pending: Vec<PrioritySpan>,
}

impl AccountEpisode {
    const fn new(now: Instant, granted: bool) -> Self {
        Self {
            service: if granted {
                Service::Granted(now)
            } else {
                Service::Waiting
            },
            last_active: now,
            qualified: false,
            remainder: Duration::ZERO,
            pending_ms: 0,
            pending: Vec::new(),
        }
    }

    fn accrue(
        &mut self,
        account: AccountId,
        end: Duration,
        elapsed: Duration,
        limits: &mut Limits,
    ) {
        // Quantize cumulative service, not both wall-clock endpoints. Carrying the
        // fraction also keeps consecutive spans touching, even on sub-ms wakes.
        let total = self.remainder + elapsed;
        let millis = u64::try_from(total.as_millis()).expect("bounded scheduler step");
        self.remainder = total.saturating_sub(Duration::from_millis(millis));
        if millis == 0 {
            return;
        }
        let end_ms = u64::try_from(
            end.saturating_sub(self.remainder)
                .as_nanos()
                .div_ceil(Duration::from_millis(1).as_nanos()),
        )
        .unwrap_or(u64::MAX);
        let start_ms = end_ms.saturating_sub(millis);
        self.pending_ms += millis;
        if self.qualified {
            limits.debit(account, end_ms, millis);
        }
        if let Some(last) = self.pending.last_mut()
            && last.end_ms == start_ms
        {
            last.end_ms = end_ms;
        } else {
            self.pending.push(PrioritySpan {
                account,
                start_ms,
                end_ms,
            });
        }
    }

    fn publish(&mut self, emitted: &mut Vec<PrioritySpan>, checkpoint: bool, limits: &mut Limits) {
        if !self.qualified {
            if self.pending_ms < QUALIFY_MS {
                return;
            }
            self.qualified = true;
            for span in &self.pending {
                limits.debit(span.account, span.end_ms, span.end_ms - span.start_ms);
            }
        } else if !checkpoint
            && matches!(self.service, Service::Granted(_))
            && self.pending_ms < PUBLISH_MS
        {
            return;
        }
        emitted.append(&mut self.pending);
        self.pending_ms = 0;
    }
}

#[derive(Default)]
pub(super) struct Episodes {
    pub(super) limits: Limits,
    previous: Option<Sample>,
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
    /// the meter ignores candidate accounts.
    pub(super) fn needs_candidates(&self, pressure: Pressure, now: Instant) -> bool {
        match pressure {
            Pressure::Saturated => true,
            Pressure::Handoff => self.handoff_deadline(now).is_some(),
            Pressure::Idle => false,
        }
    }

    #[cfg(test)]
    pub(super) fn observe(
        &mut self,
        at: Sample,
        pressure: Pressure,
        served: &[AccountId],
    ) -> Vec<PrioritySpan> {
        self.schedule(at, pressure, served, served)
    }

    pub(super) fn schedule(
        &mut self,
        at: Sample,
        pressure: Pressure,
        accounts: &[AccountId],
        grants: &[AccountId],
    ) -> Vec<PrioritySpan> {
        let emitted = self.advance(at, grants, Some((pressure, accounts)));
        if pressure == Pressure::Saturated {
            for &account in accounts {
                self.accounts.entry(account).or_insert_with(|| {
                    AccountEpisode::new(at.monotonic, grants.binary_search(&account).is_ok())
                });
            }
        }
        emitted
    }

    pub(super) fn checkpoint(&mut self, at: Sample) -> Vec<PrioritySpan> {
        // A report boundary must neither grant service nor reset the grace period.
        self.advance(at, &[], None)
    }

    fn advance(
        &mut self,
        at: Sample,
        grants: &[AccountId],
        decision: Option<(Pressure, &[AccountId])>,
    ) -> Vec<PrioritySpan> {
        let mut emitted = Vec::new();
        let previous = self.previous.unwrap_or(at);
        // Project wall time from one monotonic anchor so tiny clock-read jitter cannot
        // fragment a continuous transfer into thousands of disconnected intervals.
        let projected = previous.utc + at.monotonic.saturating_duration_since(previous.monotonic);
        let utc = if projected.abs_diff(at.utc) <= MAX_STEP {
            projected
        } else {
            at.utc
        };
        self.previous = Some(Sample { utc, ..at });
        let end = self
            .handoff_until
            .map_or(at.monotonic, |deadline| deadline.min(at.monotonic));
        let elapsed = end
            .saturating_duration_since(previous.monotonic)
            .min(MAX_STEP);
        let wall_end = utc.saturating_sub(at.monotonic.saturating_duration_since(end));
        let wall_elapsed = elapsed.min(wall_end);
        if let Some((pressure, accounts)) = decision {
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
        }
        let handoff_active = self.handoff_until.is_some();
        self.accounts.retain(|&account, episode| {
            if at.monotonic.saturating_duration_since(episode.last_active) >= QUIET_PERIOD {
                episode.publish(&mut emitted, true, &mut self.limits);
                return false;
            }
            let granted = grants.binary_search(&account).is_ok();
            // A grant confirms this refill interval. Earlier waiting alone proves
            // no benefit. A single frame cannot authorize an unlimited queue wait.
            let service_end = match episode.service {
                Service::Quiet => None,
                _ if granted => Some(end),
                Service::Waiting => None,
                Service::Granted(last) => Some(end.min(last + QUIET_PERIOD)),
            };
            if let Some(until) = service_end {
                let skipped = end.saturating_duration_since(until);
                episode.accrue(
                    account,
                    wall_end.saturating_sub(skipped),
                    wall_elapsed.saturating_sub(skipped),
                    &mut self.limits,
                );
                episode.last_active = until;
            }
            if let Some((pressure, accounts)) = decision {
                let active = match pressure {
                    Pressure::Saturated => true,
                    Pressure::Handoff => handoff_active && episode.service != Service::Quiet,
                    Pressure::Idle => false,
                } && accounts.binary_search(&account).is_ok();
                episode.service = if !active {
                    Service::Quiet
                } else if granted {
                    episode.last_active = at.monotonic;
                    Service::Granted(at.monotonic)
                } else if let Service::Granted(last) = episode.service
                    && at.monotonic < last + QUIET_PERIOD
                {
                    episode.service
                } else {
                    Service::Waiting
                };
            }
            episode.publish(&mut emitted, decision.is_none(), &mut self.limits);
            true
        });
        emitted
    }

    #[cfg(test)]
    pub(super) fn is_active(&self, account: AccountId) -> bool {
        self.accounts
            .get(&account)
            .is_some_and(|e| e.service != Service::Quiet)
    }
}

#[cfg(test)]
#[path = "contention_tests.rs"]
mod tests;
