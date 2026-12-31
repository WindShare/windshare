use super::{
    HOUR, History, MINUTE, Range, Roster, bucket_key, collection::Collection, read_totals,
    record_key, roster,
};
use crate::{Store, store::save};
use anyhow::Result;
use std::{borrow::Cow, collections::BTreeSet};

impl History {
    // The preview and the transaction must use precisely the same evidence.
    // Open and startup minutes may contribute values but never prove silence.
    pub(super) fn extend_collection(
        &self,
        into: &mut Collection,
        roster: &Roster,
        start: u64,
        end: u64,
    ) {
        // A deferred batch can start in the preceding hour or day. Replay
        // the bounded prefix for timing only, without projecting it twice.
        if self.pending.range(start..end).next().is_some() {
            let mut clock = Cow::Borrowed(&self.clock);
            let mut batches = self.pending.range(..end).peekable();
            while let Some((&at, minute)) = batches.next() {
                if at < self.first_full_minute {
                    continue;
                }
                if at >= start {
                    into.collected.include(at, at + MINUTE);
                    clock.measure(at, minute, roster, into.timeouts.get_or_insert_default());
                }
                // The usual single-minute flush borrows the committed clock.
                // Only catch-up needs a private cursor before commit.
                if batches.peek().is_some() {
                    clock.to_mut().advance(at, minute);
                }
            }
        }
        for &at in self.lost.range(start..end) {
            into.lost.include(at, at + MINUTE);
        }
    }

    // A later timer may finish first. Drain only closed minutes through its
    // deadline, merging retries into one read/write per affected projection.
    pub fn persist(&self, store: &mut impl Store, through: u64) -> Result<usize> {
        let count = self.pending.range(..=through).count();
        if count == 0 && self.lost.range(..=through).next().is_none() {
            return Ok(0);
        }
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
            let periods: BTreeSet<_> = self
                .pending
                .range(first..=through)
                .map(|(at, _)| at)
                .chain(self.lost.range(first..=through))
                .map(|at| at / width * width)
                .collect();
            for start in periods {
                let end = (start + width).min(through + MINUTE);
                self.write_period(store, prefix, start, end, &roster)?;
            }
        }
        Ok(count)
    }

    fn write_period(
        &self,
        store: &mut impl Store,
        prefix: &str,
        start: u64,
        end: u64,
        roster: &Roster,
    ) -> Result<()> {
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
                let verified = (at >= self.first_full_minute).then_some(roster);
                minute.project(scope, at, verified, &mut totals);
            }
            save(store, &id, &totals)?;
        }
        Ok(())
    }

    // Only the outer transactionSync result confirms that every projection
    // and loss marker was committed. A callback returning Ok is insufficient.
    pub fn committed(&mut self, through: u64) {
        self.pruned_hour = self.pruned_hour.max(Some(through / HOUR));
        while let Some((&at, minute)) = self.pending.first_key_value() {
            if at > through {
                break;
            }
            if at >= self.first_full_minute {
                self.clock.advance(at, minute);
            }
            self.pending.pop_first();
        }
        self.lost.retain(|&at| at > through);
    }
}
