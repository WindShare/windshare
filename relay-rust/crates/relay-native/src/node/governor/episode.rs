use super::{CATCH_UP_WINDOW, PrioritySpan, Sample, TICK};
use std::time::Duration;
use tokio::time::Instant;
use windshare_relay_access::AccountId;

// One quiet second separates unrelated spikes, independent of UTC second boundaries.
const QUIET_PERIOD: Duration = Duration::from_secs(1);
const QUALIFY_MS: u64 = 150;
// Amortize handoff of continuous service. Reports always drain the qualified tail.
const PUBLISH_MS: u64 = 1_000;

// Each account tracks its own continuous competition. Polling another lane or
// flushing a report cannot move the start of an unserved refill.
struct Competition {
    uncovered: Instant,
    handoff_end: Instant,
}

impl Competition {
    fn new(now: Instant, granted: bool) -> Self {
        Self {
            uncovered: now,
            handoff_end: if granted { now + TICK } else { now },
        }
    }

    fn confirm(
        &mut self,
        end: Instant,
        refill: Option<Duration>,
        mut record: impl FnMut(Instant, Instant),
    ) {
        // A writer may take its reserved frame on the following tick. Anything
        // beyond that handoff needs another grant, even if the queue stays full.
        let tail = self.handoff_end.min(end);
        if self.uncovered < tail {
            record(self.uncovered, tail);
            self.uncovered = tail;
        }
        if let Some(refill) = refill {
            // The pacer can release a delayed refill in one pass. A slow frame
            // may require more credit than the ordinary catch-up window.
            let horizon = refill.max(CATCH_UP_WINDOW);
            let elapsed = end.saturating_duration_since(self.uncovered).min(horizon);
            if !elapsed.is_zero() {
                record(end - elapsed, end);
                self.uncovered = end;
            }
            self.handoff_end = end + TICK;
        }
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

pub(super) struct Output<F> {
    pub(super) emitted: Vec<PrioritySpan>,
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
        output: &mut Output<impl FnMut(PrioritySpan)>,
    ) {
        // Only a gap between confirmed intervals separates bursts. A checkpoint
        // inside a refill cannot decide whether the next grant will bridge it.
        if self.last_service.is_some() && self.expired(start) {
            self.publish(&mut output.emitted);
            *self = Self::default();
        }
        self.last_service = Some(end);
        let wall_end = at
            .utc
            .saturating_sub(at.monotonic.saturating_duration_since(end));
        let total = self.remainder + (end - start).min(wall_end);
        let millis = u64::try_from(total.as_millis()).expect("bounded refill");
        self.remainder = total.saturating_sub(Duration::from_millis(millis));
        if millis == 0 {
            return;
        }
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
            (output.debit)(span);
        }
        if let Some(last) = self.pending.last_mut()
            && last.end_ms == span.start_ms
        {
            last.end_ms = end_ms;
        } else {
            self.pending.push(span);
        }
    }

    fn qualify(&mut self, output: &mut Output<impl FnMut(PrioritySpan)>) {
        if !self.qualified && self.pending_ms >= QUALIFY_MS {
            self.qualified = true;
            for &span in &self.pending {
                (output.debit)(span);
            }
            self.publish(&mut output.emitted);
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
    pub(super) fn start(now: Instant, granted: bool) -> Self {
        Self {
            competition: Some(Competition::new(now, granted)),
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
        refill: Option<Duration>,
        output: &mut Output<impl FnMut(PrioritySpan)>,
    ) {
        if let Some(active) = &mut self.competition {
            // A grant after an expired handoff belongs to a new competition.
            active.confirm(end, refill.filter(|_| end == at.monotonic), |from, to| {
                self.burst.record(account, at, from, to, output);
                self.burst.qualify(output);
            });
            if end < at.monotonic {
                self.competition = None;
            }
        }
    }

    pub(super) fn update(
        &mut self,
        now: Instant,
        competing: bool,
        granted: bool,
        emitted: &mut Vec<PrioritySpan>,
    ) -> bool {
        if competing {
            self.competition
                .get_or_insert_with(|| Competition::new(now, granted));
        } else {
            self.competition = None;
        }
        if !competing || self.burst.pending_ms >= PUBLISH_MS {
            self.publish(emitted);
        }
        competing || !self.burst.expired(now)
    }

    pub(super) fn publish(&mut self, emitted: &mut Vec<PrioritySpan>) {
        self.burst.publish(emitted);
    }
}
