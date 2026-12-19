use anyhow::{Result, anyhow};
use serde::{Deserialize, Serialize};
use windshare_relay_access::usage::{DayIntervalMs, MILLIS_PER_SECOND, canonicalize, union};

#[path = "recent.rs"]
mod recent;
use recent::Recent;

// Sparse days keep their original representation. Dense days use at most
// this many historical ranges plus two reporting cycles of exact coverage.
const STORED_INTERVAL_LIMIT: usize = 4096;

#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct DailyUsageRecord {
    pub bytes: u64,
    pub version: u64,
    #[serde(
        rename = "priority_intervals_ms",
        default,
        skip_serializing_if = "Vec::is_empty"
    )]
    pub priority_intervals: Vec<DayIntervalMs>,
    #[serde(default)]
    pub priority_ms: u64,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub(crate) recent: Option<Recent>,
}

#[derive(Default)]
pub struct Charge {
    pub changed: bool,
    pub closed_gaps: usize,
    pub closed_gap_ms: u64,
}

impl DailyUsageRecord {
    // Only whole seconds affect public balances. Fractional service survives every report.
    pub const fn priority_seconds(&self) -> u64 {
        self.priority_ms / MILLIS_PER_SECOND
    }

    pub(crate) fn charge(
        &mut self,
        bytes: u64,
        mut intervals: Vec<DayIntervalMs>,
    ) -> Result<Charge> {
        let mut charge = Charge::default();
        let previous = self.priority_ms;
        if !intervals.is_empty() {
            canonicalize(&mut intervals);
            if let Some(recent) = self.recent.take() {
                recent.restore(&mut self.priority_intervals)?;
            }
            // Compaction fills gaps only in the deduplication index. Never debit that
            // idle time, even on the next report. Late arrivals in a filled gap are free.
            let covered = coverage_ms(&self.priority_intervals);
            self.priority_intervals = union(&self.priority_intervals, &intervals);
            let added = coverage_ms(&self.priority_intervals) - covered;
            self.priority_ms = previous.min(covered) + added;
            if self.priority_intervals.len() > STORED_INTERVAL_LIMIT {
                self.recent = Recent::split(&mut self.priority_intervals);
                charge.closed_gaps = self
                    .priority_intervals
                    .len()
                    .saturating_sub(STORED_INTERVAL_LIMIT);
                charge.closed_gap_ms =
                    coalesce_smallest_gaps(&mut self.priority_intervals, STORED_INTERVAL_LIMIT);
            }
        }
        if bytes == 0 && previous == self.priority_ms {
            return Ok(charge);
        }
        self.bytes = self
            .bytes
            .checked_add(bytes)
            .ok_or_else(|| anyhow!("usage overflow"))?;
        self.version = self
            .version
            .checked_add(1)
            .ok_or_else(|| anyhow!("entitlement version exhausted"))?;
        charge.changed = true;
        Ok(charge)
    }
}

fn coverage_ms(intervals: &[DayIntervalMs]) -> u64 {
    intervals.iter().map(|i| i.duration_ms()).sum()
}

fn coalesce_smallest_gaps(intervals: &mut Vec<DayIntervalMs>, limit: usize) -> u64 {
    if intervals.len() <= limit {
        return 0;
    }
    // Closing the smallest gaps minimizes the loss of late reports. Break ties by
    // position so the same union always yields the same retained boundaries.
    let close = intervals.len() - limit;
    let mut gaps: Vec<_> = intervals
        .windows(2)
        .enumerate()
        .map(|(index, pair)| (pair[1].0 - pair[0].1, index))
        .collect();
    let cutoff = *gaps.select_nth_unstable(close - 1).1;
    let mut closed_ms = 0;
    let mut kept = 0;
    for index in 1..intervals.len() {
        let next = intervals[index];
        if (next.0 - intervals[kept].1, index - 1) <= cutoff {
            closed_ms += u64::from(next.0 - intervals[kept].1);
            intervals[kept].1 = next.1;
        } else {
            kept += 1;
            intervals[kept] = next;
        }
    }
    intervals.truncate(kept + 1);
    closed_ms
}
