use super::{PrioritySpan, QUALIFY_MS, Sample, TICK};
use std::time::Duration;
use tokio::time::Instant;
use windshare_relay_access::AccountId;

// One quiet second separates unrelated spikes, independent of UTC second boundaries.
const QUIET_PERIOD: Duration = Duration::from_secs(1);
// Amortize handoff of continuous service. Reports always drain the qualified tail.
const PUBLISH_MS: u64 = 1_000;

#[derive(Clone, Copy)]
pub(super) enum Turn {
    Waiting,
    Peer,
    Granted,
}

enum Competition {
    Opening {
        since: Instant,
    },
    Queued,
    Serving {
        through: Instant,
        handoff_end: Instant,
        intervening_turn: bool,
    },
}

impl Competition {
    fn new(now: Instant, turn: Turn) -> Self {
        match turn {
            Turn::Granted => Self::Serving {
                through: now,
                handoff_end: now + TICK,
                intervening_turn: false,
            },
            Turn::Waiting | Turn::Peer => Self::Opening { since: now },
        }
    }

    fn confirm(&mut self, end: Instant, turn: Turn) -> Option<(Instant, Instant)> {
        let granted = matches!(turn, Turn::Granted);
        let interval = match self {
            // Only the account that wins the opening turn can claim it.
            // A later first grant cannot backfill time spent behind peers.
            Self::Opening { since } => match turn {
                Turn::Waiting => None,
                Turn::Peer => {
                    *self = Self::Queued;
                    None
                }
                Turn::Granted => {
                    (end.duration_since(*since) < QUIET_PERIOD).then_some((*since, end))
                }
            },
            Self::Queued => None,
            Self::Serving {
                through,
                handoff_end,
                intervening_turn,
            } => {
                // A sparse pair alone cannot prove service throughout a long
                // silence. Keep the boundary until a further grant confirms
                // rotation, even if this account wins consecutive turns.
                let continuous =
                    *intervening_turn || end.duration_since(*handoff_end) < QUIET_PERIOD;
                if !granted || !continuous {
                    *intervening_turn |= !matches!(turn, Turn::Waiting);
                    let start = *through;
                    *through = end.min(*handoff_end);
                    return (start < *through).then_some((start, *through));
                }
                Some((*through, end))
            }
        };
        if granted {
            *self = Self::new(end, turn);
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
    pub(super) fn start(now: Instant, turn: Turn) -> Self {
        Self {
            competition: Some(Competition::new(now, turn)),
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
        turn: Turn,
        output: &mut Output<'_, impl FnMut(PrioritySpan, &mut Vec<PrioritySpan>)>,
    ) {
        if let Some(active) = &mut self.competition {
            // A grant after an expired handoff belongs to a new competition.
            let turn = if end == at.monotonic {
                turn
            } else {
                Turn::Waiting
            };
            if let Some((from, to)) = active.confirm(end, turn) {
                self.burst.record(account, at, from, to, output);
                self.burst.qualify(output);
            }
            if end < at.monotonic {
                self.competition = None;
            }
        }
    }

    pub(super) fn observe(
        &mut self,
        account: AccountId,
        at: Sample,
        end: Instant,
        turn: Turn,
        competing: bool,
        output: &mut Output<'_, impl FnMut(PrioritySpan, &mut Vec<PrioritySpan>)>,
    ) -> bool {
        let now = at.monotonic;
        self.confirm(account, at, end, turn, output);
        if competing {
            self.competition
                .get_or_insert_with(|| Competition::new(now, turn));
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
