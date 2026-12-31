use super::{
    HOUR, History, MINUTE, Range, Roster, bucket_key, collection::Collection, read_totals,
    record_key, roster, runs::Interval, timeouts::Clock,
};
use crate::{Store, store::save};
use anyhow::Result;
use std::collections::BTreeSet;

// The first checkpoint must outlast the three-minute freshness allowance.
// Bound the extra idle lifetime even if the entire fleet disappears overnight.
const IDLE_CHECKPOINT: u64 = 5 * MINUTE;
const MAX_IDLE_OBSERVATION: u64 = 30 * MINUTE;

impl History {
    pub fn next_idle_checkpoint(&self) -> Option<u64> {
        let stop = self.last_relay_end? + MAX_IDLE_OBSERVATION;
        (self.sealed_until < stop).then(|| (self.sealed_until + IDLE_CHECKPOINT).min(stop))
    }

    // The preview and the transaction must use precisely the same evidence.
    // Open and startup minutes may contribute values but never prove silence.
    pub(super) fn extend_collection(
        &self,
        into: &mut Collection,
        roster: &Roster,
        start: u64,
        end: u64,
    ) {
        if end <= self.sealed_until {
            return;
        }
        for (from, to) in self.lost.during(start, end) {
            into.lost.include(from, to);
        }
        let first = self.sealed_until.max(self.clock.since);
        for span in self.lost.gaps(first, end) {
            let from = start.max(span.start);
            if from >= span.end {
                continue;
            }
            into.collected.include(from, span.end);
            let clock = if span.start == first {
                &self.clock
            } else {
                &Clock::new(span.start)
            };
            clock.project(
                Interval {
                    start: from,
                    end: span.end,
                },
                self.pending.range(span.start..span.end),
                roster,
                into.timeouts.get_or_insert_default(),
            );
        }
    }

    // A later timer may finish first. Drain only closed minutes through its
    // deadline, merging retries into one read/write per affected projection.
    pub fn persist(&self, store: &mut impl Store, through: u64) -> Result<usize> {
        if through < self.sealed_until {
            return Ok(0);
        }
        let count = self.pending.range(..=through).count();
        let roster = self.roster(store)?;
        let prune = self.pruned_hour != Some(through / HOUR);
        if prune {
            roster::prune(store, through)?;
        }
        for range in [Range::Hours, Range::Days] {
            let (prefix, width, _) = range.layout();
            let first = range.first(through);
            if prune {
                store.delete_range(prefix, &bucket_key(prefix, first))?;
            }
            // A quiet period owes one fleet row even if there are no event
            // batches. Bound catch-up by retention, not the length of the gap.
            let oldest = first.max(self.sealed_until / width * width);
            for start in (oldest..=through).step_by(usize::try_from(width)?) {
                let end = (start + width).min(through + MINUTE);
                self.write_period(store, range, start, end, &roster)?;
            }
        }
        Ok(count)
    }

    fn write_period(
        &self,
        store: &mut impl Store,
        range: Range,
        start: u64,
        end: u64,
        roster: &Roster,
    ) -> Result<()> {
        let (prefix, _, _) = range.layout();
        let minutes = self.pending.range(start..end);
        let nodes: BTreeSet<_> = minutes.clone().flat_map(|(_, m)| m.relays.keys()).collect();
        for scope in std::iter::once(None).chain(nodes.into_iter().map(Some)) {
            let id = record_key(prefix, start, scope);
            let mut totals = read_totals(store, &id)?;
            if scope.is_none() {
                let before = totals.collection.timeouts.as_ref().map_or(0, |t| t.seconds);
                self.extend_collection(&mut totals.collection, roster, start, end);
                if let Some(timeouts) = &totals.collection.timeouts
                    && timeouts.seconds > before
                {
                    tracing::debug!(
                        event = "monitor_timeouts_projected",
                        id,
                        end,
                        added_seconds = timeouts.seconds - before,
                        period_nodes = timeouts.nodes.len()
                    );
                }
            }
            for (&at, minute) in minutes.clone() {
                let verified = (at >= self.clock.since).then_some(roster);
                minute.project(range, scope, at, verified, &mut totals);
            }
            save(store, &id, &totals)?;
        }
        Ok(())
    }

    // Only the outer transactionSync result confirms that every projection
    // and loss marker was committed. A callback returning Ok is insufficient.
    pub fn committed(&mut self, through: u64) {
        if through < self.sealed_until {
            return;
        }
        let end = through + MINUTE;
        if let Some((_, until)) = self.lost.during(self.sealed_until, end).last() {
            self.clock = Clock::new(until);
        }
        self.lost = self.lost.since(end);
        self.sealed_until = end;
        self.pruned_hour = Some(through / HOUR);
        while let Some((&at, minute)) = self.pending.first_key_value() {
            if at > through {
                break;
            }
            if !minute.relays.is_empty() {
                self.last_relay_end = Some(at + MINUTE);
                if at >= self.clock.since {
                    self.clock.advance(at, minute);
                }
            }
            self.pending.pop_first();
        }
    }
}
