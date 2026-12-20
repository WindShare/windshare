use super::{PrioritySpan, QUALIFY_MS, Sample, Turn};
use std::time::Duration;
use tokio::time::Instant;
use windshare_relay_access::AccountId;

// One quiet second separates unrelated spikes, independent of UTC second boundaries.
const QUIET_PERIOD: Duration = Duration::from_secs(1);
// Amortize handoff of continuous service. Reports always drain the qualified tail.
const PUBLISH_MS: u64 = 1_000;

/// Claims from a single refill share their predecessor even if the writers
/// consume them in a different order.
#[derive(Clone, Copy)]
pub(super) struct Claim {
    pub(super) turn: Turn,
    pub(super) handoff_end: Instant,
}

impl Claim {
    fn opening(self, since: Instant) -> Option<(Instant, Instant)> {
        // Only the winner can confirm the time spent earning the first
        // frame. Its own delay between reservation and claim stays free.
        (since < self.turn.issued
            && !self.turn.has_predecessor_after(since)
            && self.turn.issued.duration_since(since) < QUIET_PERIOD)
            .then_some((since, self.turn.issued))
    }
}

enum AccountService {
    Waiting { since: Instant },
    Serving(Progress),
}

impl AccountService {
    fn claim(&mut self, end: Instant, claim: Claim) -> Option<(Instant, Instant)> {
        match self {
            Self::Waiting { since } => {
                let since = *since;
                if claim.turn.issued < since {
                    return None;
                }
                *self = Self::Serving(Progress {
                    pending_opening: claim.turn.has_predecessor_after(since).then_some(since),
                    issued: claim.turn.issued,
                    through: end,
                    handoff_end: claim.handoff_end,
                });
                claim.opening(since)
            }
            Self::Serving(progress) => progress.claim(end, claim),
        }
    }
}

struct Progress {
    pending_opening: Option<Instant>,
    issued: Instant,
    through: Instant,
    handoff_end: Instant,
}

impl Progress {
    fn claim(&mut self, end: Instant, claim: Claim) -> Option<(Instant, Instant)> {
        // Parallel connections can claim in either order. An older
        // grant can still confirm the opening once, never rewind service.
        if claim.turn.issued < self.issued {
            let interval = claim.opening(self.pending_opening?)?;
            self.pending_opening = None;
            return Some(interval);
        }
        if claim.turn.issued == self.issued {
            if end == self.through {
                self.handoff_end = self.handoff_end.max(claim.handoff_end);
            }
            return None;
        }
        if claim.turn.has_predecessor_after(self.issued)
            || end.duration_since(self.handoff_end) < QUIET_PERIOD
        {
            self.issued = claim.turn.issued;
            self.handoff_end = claim.handoff_end;
            return self.extend(end);
        }
        // A single sparse pair cannot establish a long rotation. The
        // next public turn can still confirm the remainder.
        self.handoff(end)
    }

    fn handoff(&mut self, end: Instant) -> Option<(Instant, Instant)> {
        self.extend(end.min(self.handoff_end))
    }

    fn extend(&mut self, end: Instant) -> Option<(Instant, Instant)> {
        (end > self.through).then(|| (std::mem::replace(&mut self.through, end), end))
    }
}

#[derive(Default)]
pub(super) struct Episode {
    service: Option<AccountService>,
    burst: Burst,
}

#[derive(Default)]
struct Burst {
    last_service: Option<Instant>,
    qualified: bool,
    remainder: Duration,
    pending_ms: u64,
    pending: Vec<PrioritySpan>,
}

pub(super) struct Output<'a, F> {
    pub(super) emitted: &'a mut Vec<PrioritySpan>,
    pub(super) debit: F,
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
        // Only a gap between confirmed intervals separates bursts. A checkpoint
        // inside a rotation cannot decide whether the next grant will bridge it.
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
            self.qualify(output);
        }
    }

    fn qualify(
        &mut self,
        output: &mut Output<'_, impl FnMut(PrioritySpan, &mut Vec<PrioritySpan>)>,
    ) {
        if self.pending_ms >= QUALIFY_MS {
            self.qualified = true;
            for span in self.pending.drain(..) {
                (output.debit)(span, output.emitted);
            }
            self.pending_ms = 0;
        }
    }

    fn publish(&mut self, emitted: &mut Vec<PrioritySpan>) {
        if self.qualified {
            emitted.append(&mut self.pending);
            self.pending_ms = 0;
        }
    }
}

impl Episode {
    pub(super) fn start(since: Instant) -> Self {
        Self {
            service: Some(AccountService::Waiting { since }),
            burst: Burst::default(),
        }
    }

    pub(super) const fn active(&self) -> bool {
        self.service.is_some()
    }

    pub(super) fn claim(
        &mut self,
        account: AccountId,
        at: Sample,
        claim: Claim,
        output: &mut Output<'_, impl FnMut(PrioritySpan, &mut Vec<PrioritySpan>)>,
    ) {
        if let Some(active) = &mut self.service
            && let Some((from, to)) = active.claim(at.monotonic, claim)
        {
            self.burst.record(account, at, from, to, output);
        }
    }

    // An observation can only finish an existing handoff. Keep it separate
    // from allocation confirmation, since most polls see no new claims.
    pub(super) fn finish_handoff(
        &mut self,
        account: AccountId,
        at: Sample,
        end: Instant,
        output: &mut Output<'_, impl FnMut(PrioritySpan, &mut Vec<PrioritySpan>)>,
    ) {
        if let Some(AccountService::Serving(progress)) = &mut self.service
            && let Some((from, to)) = progress.handoff(end)
        {
            self.burst.record(account, at, from, to, output);
        }
    }

    pub(super) fn observe(
        &mut self,
        account: AccountId,
        at: Sample,
        end: Instant,
        competing: bool,
        output: &mut Output<'_, impl FnMut(PrioritySpan, &mut Vec<PrioritySpan>)>,
    ) -> bool {
        let now = at.monotonic;
        self.finish_handoff(account, at, end, output);
        // Only a scheduling observation can break a rotation. A checkpoint
        // between two regular wakes can publish its tail but cannot time it out.
        if end < now {
            self.service = None;
        }
        if competing {
            self.service
                .get_or_insert(AccountService::Waiting { since: now });
        } else {
            self.service = None;
        }
        if !competing || self.burst.pending_ms >= PUBLISH_MS {
            self.publish(output.emitted);
        }
        competing || !self.burst.expired(now)
    }

    pub(super) fn publish(&mut self, emitted: &mut Vec<PrioritySpan>) {
        self.burst.publish(emitted);
    }
}
