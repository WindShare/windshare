use crate::{entitlement::DAY_SECONDS, trust::CLOCK_SKEW};
use alloc::vec::Vec;
use serde::{Deserialize, Serialize};

/// Half-open UTC milliseconds relative to one usage day. The tuple is also its wire form.
#[derive(Clone, Copy, Debug, Eq, Ord, PartialEq, PartialOrd, Serialize, Deserialize)]
pub struct DayIntervalMs(pub u32, pub u32);

pub const MILLIS_PER_SECOND: u64 = 1_000;
pub const DAY_MILLIS: u64 = DAY_SECONDS * MILLIS_PER_SECOND;
pub const MAX_RECORD_INTERVALS: usize = 4096;

impl DayIntervalMs {
    pub fn absolute_end_seconds(self, day: u64) -> Option<u64> {
        day.checked_mul(DAY_SECONDS)?
            .checked_add(u64::from(self.1).div_ceil(MILLIS_PER_SECOND))
    }

    pub const fn duration_ms(self) -> u64 {
        self.1.saturating_sub(self.0) as u64
    }
}

pub(super) fn valid(intervals: &[DayIntervalMs], day: u64, created_at: u64) -> bool {
    intervals.len() <= MAX_RECORD_INTERVALS
        && intervals
            .iter()
            .all(|i| i.0 < i.1 && u64::from(i.1) <= DAY_MILLIS)
        && intervals.windows(2).all(|pair| pair[0].1 < pair[1].0)
        && intervals.last().is_none_or(|last| {
            last.absolute_end_seconds(day)
                .is_some_and(|end| end <= created_at.saturating_add(CLOCK_SKEW))
        })
}

/// Fold touching and overlapping intervals in place, keeping disjoint gaps lossless.
pub fn canonicalize(intervals: &mut Vec<DayIntervalMs>) {
    intervals.sort_unstable();
    intervals.dedup_by(|next, previous| {
        if next.0 <= previous.1 {
            previous.1 = previous.1.max(next.1);
            true
        } else {
            false
        }
    });
}

/// A linear union of two canonical sets. Adjacent spans can arrive from different
/// nodes, or from writes racing a failed outbox transaction.
pub fn union(left: &[DayIntervalMs], right: &[DayIntervalMs]) -> Vec<DayIntervalMs> {
    let mut result: Vec<DayIntervalMs> = Vec::with_capacity(left.len() + right.len());
    let mut a = left.iter().copied().peekable();
    let mut b = right.iter().copied().peekable();
    while let Some(next) = match (a.peek(), b.peek()) {
        (Some(l), Some(r)) if l <= r => a.next(),
        (_, Some(_)) => b.next(),
        _ => a.next(),
    } {
        if let Some(last) = result.last_mut()
            && next.0 <= last.1
        {
            last.1 = last.1.max(next.1);
        } else {
            result.push(next);
        }
    }
    result
}
