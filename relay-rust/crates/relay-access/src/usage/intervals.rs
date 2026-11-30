use crate::{entitlement::DAY_SECONDS, trust::CLOCK_SKEW};
use alloc::vec::Vec;
use serde::{Deserialize, Serialize};

/// Half-open UTC seconds relative to one usage day. The tuple is also its wire form.
#[derive(Clone, Copy, Debug, Eq, Ord, PartialEq, PartialOrd, Serialize, Deserialize)]
pub struct DayInterval(pub u32, pub u32);

pub const MAX_RECORD_INTERVALS: usize = 4096;

impl DayInterval {
    pub fn absolute_end(self, day: u64) -> Option<u64> {
        day.checked_mul(DAY_SECONDS)?.checked_add(u64::from(self.1))
    }

    pub const fn seconds(self) -> u64 {
        self.1.saturating_sub(self.0) as u64
    }
}

pub(super) fn valid(intervals: &[DayInterval], day: u64, created_at: u64) -> bool {
    intervals.len() <= MAX_RECORD_INTERVALS
        && intervals
            .iter()
            .all(|i| i.0 < i.1 && u64::from(i.1) <= DAY_SECONDS)
        && intervals.windows(2).all(|pair| pair[0].1 < pair[1].0)
        && intervals.last().is_none_or(|last| {
            last.absolute_end(day)
                .is_some_and(|end| end <= created_at.saturating_add(CLOCK_SKEW))
        })
}

/// Fold touching and overlapping intervals in place, keeping disjoint gaps lossless.
pub fn canonicalize(intervals: &mut Vec<DayInterval>) {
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

/// A linear union of two canonical sets. Adjacent seconds can arrive from different
/// nodes, or from writes racing a failed outbox transaction.
pub fn union(left: &[DayInterval], right: &[DayInterval]) -> Vec<DayInterval> {
    let mut result: Vec<DayInterval> = Vec::with_capacity(left.len() + right.len());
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
