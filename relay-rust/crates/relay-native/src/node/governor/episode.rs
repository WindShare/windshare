use super::{PrioritySpan, QUALIFY_MS, Sample};
use std::time::Duration;
use tokio::time::Instant;
use windshare_relay_access::AccountId;

// One quiet second separates unrelated spikes, independent of UTC second boundaries.
pub(super) const QUIET_PERIOD: Duration = Duration::from_secs(1);
// Amortize handoff of continuous service. Reports always drain the qualified tail.
const PUBLISH_MS: u64 = 1_000;

/// Claims from a single refill share their predecessor even if the writers
/// consume them in a different order.
#[derive(Clone, Copy)]
pub(super) struct Claim {
    pub(super) issued: Instant,
    pub(super) previous: Option<Instant>,
    pub(super) handoff_end: Instant,
}

enum Competition {
    Opening {
        since: Instant,
    },
    Serving {
        through: Instant,
        issued: Instant,
        handoff_end: Instant,
    },
}

impl Competition {
    fn confirm(&mut self, end: Instant, claim: Option<Claim>) -> Option<(Instant, Instant)> {
        let interval = match self {
            Self::Opening { since } => {
                // The first winner can confirm the opening turn. A later winner
                // has spent that time queued behind somebody else.
                let current = claim?;
                if current.issued < *since {
                    return None;
                }
                // A late first claim confirms the opening reservation, not
                // the time the task spent asleep before it picked it up.
                (current.previous.is_none_or(|previous| previous <= *since)
                    && current.issued.duration_since(*since) < QUIET_PERIOD)
                    .then_some((*since, current.issued))
            }
            Self::Serving {
                through,
                issued,
                handoff_end,
            } => {
                // A single sparse pair cannot establish a long rotation. Leave
                // its boundary in place for another public turn to confirm.
                let continuous = claim.is_some_and(|current| {
                    current.previous.is_some_and(|previous| previous > *issued)
                        || end.duration_since(*handoff_end) < QUIET_PERIOD
                });
                if !continuous {
                    let start = *through;
                    *through = end.min(*handoff_end);
                    return (start < *through).then_some((start, *through));
                }
                Some((*through, end))
            }
        };
        if let Some(last) = claim {
            *self = Self::Serving {
                through: end,
                issued: last.issued,
                handoff_end: last.handoff_end,
            };
        }
        interval.filter(|(start, finish)| start < finish)
    }
}

#[derive(Default)]
pub(super) struct Episode {
    competition: Option<Competition>,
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
        self.last_service = Some(end);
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
        }
    }

    fn qualify(
        &mut self,
        output: &mut Output<'_, impl FnMut(PrioritySpan, &mut Vec<PrioritySpan>)>,
    ) {
        if !self.qualified && self.pending_ms >= QUALIFY_MS {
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
            competition: Some(Competition::Opening { since }),
            burst: Burst::default(),
        }
    }

    pub(super) const fn active(&self) -> bool {
        self.competition.is_some()
    }

    pub(super) fn confirm(
        &mut self,
        account: AccountId,
        at: Sample,
        end: Instant,
        claim: Option<Claim>,
        output: &mut Output<'_, impl FnMut(PrioritySpan, &mut Vec<PrioritySpan>)>,
    ) {
        if let Some(active) = &mut self.competition
            && let Some((from, to)) = active.confirm(end, claim)
        {
            self.burst.record(account, at, from, to, output);
            self.burst.qualify(output);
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
        self.confirm(account, at, end, None, output);
        // Only a scheduling observation can break a rotation. A checkpoint
        // between two regular wakes can publish its tail but cannot time it out.
        if end < now {
            self.competition = None;
        }
        if competing {
            self.competition
                .get_or_insert(Competition::Opening { since: now });
        } else {
            self.competition = None;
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
