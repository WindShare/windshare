use super::{PrioritySpan, TICK};
use std::{
    collections::BTreeMap,
    time::{Duration, SystemTime, UNIX_EPOCH},
};
use tokio::time::Instant;
use windshare_relay_access::{AccountId, Issuer, Principal, entitlement::Class};

// One quiet second separates unrelated spikes, independent of UTC second boundaries.
const QUIET_PERIOD: Duration = Duration::from_secs(1);
const QUALIFY_MS: u64 = 150;
// Batch sustained service outside the governor lock without losing the tail on idle.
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

struct AccountEpisode {
    active: bool,
    last_active: Instant,
    qualified: bool,
    pending_ms: u64,
    pending: Vec<PrioritySpan>,
}

impl AccountEpisode {
    const fn new(now: Instant) -> Self {
        Self {
            active: true,
            last_active: now,
            qualified: false,
            pending_ms: 0,
            pending: Vec::new(),
        }
    }

    fn accrue(&mut self, span: PrioritySpan) {
        if span.start_ms >= span.end_ms {
            return;
        }
        self.pending_ms += span.end_ms - span.start_ms;
        if let Some(last) = self.pending.last_mut()
            && last.end_ms == span.start_ms
        {
            last.end_ms = span.end_ms;
        } else {
            self.pending.push(span);
        }
    }

    fn publish(&mut self, emitted: &mut Vec<PrioritySpan>) {
        if !self.qualified {
            if self.pending_ms < QUALIFY_MS {
                return;
            }
            self.qualified = true;
        } else if self.active && self.pending_ms < PUBLISH_MS {
            return;
        }
        emitted.append(&mut self.pending);
        self.pending_ms = 0;
    }
}

#[derive(Default)]
pub(super) struct Episodes {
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
            .take()
            .map_or(at.monotonic, |deadline| deadline.min(at.monotonic));
        let elapsed = end
            .saturating_duration_since(previous.monotonic)
            .min(MAX_STEP);
        let wall_end = utc.saturating_sub(at.monotonic.saturating_duration_since(end));
        let wall_start = wall_end.saturating_sub(elapsed);
        let start_ms = u64::try_from(wall_start.as_millis()).unwrap_or(u64::MAX);
        let end_ms = u64::try_from(wall_end.as_millis()).unwrap_or(u64::MAX);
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
            if at.monotonic.saturating_duration_since(episode.last_active) >= QUIET_PERIOD {
                episode.active = false;
                episode.publish(&mut emitted);
                return false;
            }
            if episode.active {
                episode.last_active = end;
                episode.accrue(PrioritySpan {
                    account,
                    start_ms,
                    end_ms,
                });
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
            if episode.active {
                episode.last_active = at.monotonic;
            }
            episode.publish(&mut emitted);
            true
        });
        if pressure == Pressure::Saturated {
            for &account in accounts {
                self.accounts
                    .entry(account)
                    .or_insert_with(|| AccountEpisode::new(at.monotonic));
            }
        }
        emitted
    }

    #[cfg(test)]
    pub(super) fn is_active(&self, account: AccountId) -> bool {
        self.accounts.get(&account).is_some_and(|e| e.active)
    }
}

#[cfg(test)]
#[path = "contention_tests.rs"]
mod tests;
