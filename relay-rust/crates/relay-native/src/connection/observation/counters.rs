use std::{
    sync::atomic::{AtomicU64, Ordering::Relaxed},
    time::Duration,
};
use tokio::time::Instant;

#[derive(Default)]
pub struct Counter(AtomicU64);

impl Counter {
    pub fn increment(&self) {
        self.0.fetch_add(1, Relaxed);
    }

    pub fn get(&self) -> u64 {
        self.0.load(Relaxed)
    }
}

#[derive(Default)]
pub struct Counters {
    pub ended: Counter,
    pub join_not_found: Counter,
    pub silent: Counter,
    pub read_errors: Counter,
    pub write_errors: Counter,
    pub drain_expired: Counter,
    pub active_disconnected: Counter,
    pub owner_detached: Counter,
    pub owner_resumed: Counter,
    pub suppressed: Counter,
    samples: Samples,
}

// One sender can strand many receivers. Neither unrelated transfers nor
// receiver churn should exhaust the budget for that failure.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(super) enum Incident {
    SenderLoss,
    ReceiverLoss,
    Drain,
    Read,
    Write,
    Silent,
    Internal,
}

const SAMPLE_INTERVAL: Duration = Duration::from_secs(10);
struct Samples {
    start: Instant,
    next: [AtomicU64; Incident::Internal as usize + 1],
}

impl Default for Samples {
    fn default() -> Self {
        Self {
            start: Instant::now(),
            next: Default::default(),
        }
    }
}

impl Counters {
    pub(super) fn permit(&self, incident: Incident) -> bool {
        let now = self.samples.start.elapsed().as_secs();
        let allowed = self.samples.next[incident as usize]
            .try_update(Relaxed, Relaxed, |next| {
                (now >= next).then(|| now.saturating_add(SAMPLE_INTERVAL.as_secs()))
            })
            .is_ok();
        if !allowed {
            self.suppressed.increment();
        }
        allowed
    }
}

#[cfg(test)]
#[path = "counters_tests.rs"]
mod tests;
