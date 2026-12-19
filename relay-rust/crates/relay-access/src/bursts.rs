//! Best-effort counts for edge admission. Hosts supply the reporting window
//! and own logging. No source identity or request data is retained.
use alloc::collections::BTreeMap;

const REPORT_EVERY: u32 = 100;

#[derive(Default)]
struct Pending {
    window: Option<u64>,
    count: u32,
}

#[derive(Default)]
pub struct RejectionCounts {
    pending: BTreeMap<&'static str, Pending>,
}

impl RejectionCounts {
    /// Report the first rejection per operation and window, then batch floods.
    /// Carry the remainder to the next report without timers or durable writes.
    /// An isolate shutdown can drop a partial batch.
    pub fn record(&mut self, operation: &'static str, window: u64) -> Option<u32> {
        let pending = self.pending.entry(operation).or_default();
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
