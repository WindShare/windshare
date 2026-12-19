//! Best-effort counts for edge admission. Hosts supply the reporting window
//! and own logging. No source identity or request data is retained.
use alloc::collections::BTreeMap;

const REPORT_EVERY: u32 = 100;

#[derive(Default)]
struct Pending {
    window: Option<u64>,
    count: u32,
}

/// Only the bucket participates in the limiter key. Rejections must retain
/// both labels so a batch never attributes one operation's traffic to another.
#[derive(Clone, Copy, PartialEq, Eq, PartialOrd, Ord)]
pub struct BurstRoute {
    pub operation: &'static str,
    pub bucket: &'static str,
}

#[derive(Default)]
pub struct RejectionCounts {
    pending: BTreeMap<BurstRoute, Pending>,
}

impl RejectionCounts {
    /// Report the first rejection per operation and window, then batch floods.
    /// Carry the remainder to the next report without timers or durable writes.
    /// An isolate shutdown can drop a partial batch.
    pub fn record(&mut self, route: BurstRoute, window: u64) -> Option<u32> {
        let pending = self.pending.entry(route).or_default();
        pending.count += 1;
        if pending.window == Some(window) && pending.count < REPORT_EVERY {
            return None;
        }
        pending.window = Some(window);
        Some(core::mem::take(&mut pending.count))
    }
}

#[cfg(test)]
#[path = "bursts_tests.rs"]
mod tests;
