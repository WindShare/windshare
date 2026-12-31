use super::{
    HOUR, History, MINUTE, Range, Roster, bucket_key, collection::Collection, read_totals,
    record_key, roster,
};
use crate::{Store, store::save};
use anyhow::Result;
use std::collections::BTreeSet;

impl History {
    // The preview and the transaction must use precisely the same evidence.
    // Open and startup minutes may contribute values but never prove silence.
    pub(super) fn extend_collection(&self, into: &mut Collection, start: u64, end: u64) {
        for (&at, _) in self.pending.range(start..end) {
            if at >= self.first_full_minute {
                into.collected.include(at, at + MINUTE);
            }
        }
        for &at in self.lost.range(start..end) {
            into.lost.include(at, at + MINUTE);
        }
    }

    // A later timer may finish first. Drain only closed minutes through its
    // deadline, merging retries into one read/write per affected projection.
    pub fn persist(&self, store: &mut impl Store, through: u64) -> Result<usize> {
        let mut pending = self.pending.range(..=through);
        let count = pending.clone().count();
        if count == 0 && self.lost.range(..=through).next().is_none() {
            return Ok(0);
        }
        let roster = pending
            .any(|(_, m)| !m.relays.is_empty())
            .then(|| self.roster(store))
            .transpose()?;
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
                self.write_period(store, prefix, start, end, roster.as_deref())?;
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
        roster: Option<&Roster>,
    ) -> Result<()> {
        let minutes = self.pending.range(start..end);
        let nodes: BTreeSet<_> = minutes.clone().flat_map(|(_, m)| m.relays.keys()).collect();
        for scope in std::iter::once(None).chain(nodes.into_iter().map(Some)) {
            let id = record_key(prefix, start, scope);
            let mut totals = read_totals(store, &id)?;
            if scope.is_none() {
                self.extend_collection(&mut totals.collection, start, end);
            }
            for (&at, minute) in minutes.clone() {
                let verified = roster.filter(|_| at >= self.first_full_minute);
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
        self.pending.retain(|&at, _| at > through);
        self.lost.retain(|&at| at > through);
    }
}
