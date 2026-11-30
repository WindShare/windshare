use anyhow::{Result, anyhow};
use serde::{Deserialize, Serialize};
use windshare_relay_access::usage::{DayInterval, canonicalize, union};

// Keeps a worst-case day comfortably within one Durable Object value.
const STORED_INTERVAL_LIMIT: usize = 4096;

#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct DailyUsageRecord {
    pub bytes: u64,
    pub version: u64,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub priority_intervals: Vec<DayInterval>,
    #[serde(default)]
    pub priority_seconds: u64,
}

impl DailyUsageRecord {
    pub(crate) fn charge(&mut self, bytes: u64, mut intervals: Vec<DayInterval>) -> Result<bool> {
        let previous = self.priority_seconds;
        if !intervals.is_empty() {
            canonicalize(&mut intervals);
            self.priority_intervals = union(&self.priority_intervals, &intervals);
            coalesce_smallest_gaps(&mut self.priority_intervals, STORED_INTERVAL_LIMIT);
            self.priority_seconds = self.priority_intervals.iter().map(|i| i.seconds()).sum();
        }
        if bytes == 0 && previous == self.priority_seconds {
            return Ok(false);
        }
        self.bytes = self
            .bytes
            .checked_add(bytes)
            .ok_or_else(|| anyhow!("usage overflow"))?;
        self.version = self
            .version
            .checked_add(1)
            .ok_or_else(|| anyhow!("entitlement version exhausted"))?;
        Ok(true)
    }
}

fn coalesce_smallest_gaps(intervals: &mut Vec<DayInterval>, limit: usize) {
    if intervals.len() <= limit {
        return;
    }
    // Closing the smallest gaps minimizes the extra seconds billed. Break ties by
    // position so the same union always yields the same retained boundaries.
    let close = intervals.len() - limit;
    let mut gaps: Vec<_> = intervals
        .windows(2)
        .enumerate()
        .map(|(index, pair)| (pair[1].0 - pair[0].1, index))
        .collect();
    let cutoff = *gaps.select_nth_unstable(close - 1).1;
    let mut kept = 0;
    for index in 1..intervals.len() {
        let next = intervals[index];
        if (next.0 - intervals[kept].1, index - 1) <= cutoff {
            intervals[kept].1 = next.1;
        } else {
            kept += 1;
            intervals[kept] = next;
        }
    }
    intervals.truncate(kept + 1);
}
