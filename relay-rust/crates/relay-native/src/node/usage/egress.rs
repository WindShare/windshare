use super::super::Metrics;
use std::{collections::VecDeque, sync::Mutex, time::Duration};
use tokio::time::{Instant, sleep_until};
use windshare_relay_access::usage::{EGRESS_WINDOW_SECONDS, REPORT_INTERVAL_SECONDS};

const WINDOW: Duration = Duration::from_secs(EGRESS_WINDOW_SECONDS);
// A delayed wake can still measure a rate, but a much longer average would
// misrepresent the resolution of a five-second peak.
const MAX_WINDOW: Duration = WINDOW.saturating_add(Duration::from_secs(1));
// A timer and a status due together can be polled in either order.
const MAX_AGE: Duration = Duration::from_secs(REPORT_INTERVAL_SECONDS + EGRESS_WINDOW_SECONDS);

#[derive(Default)]
pub(super) struct Egress(Mutex<Sampler>);

impl Egress {
    pub(super) async fn run(&self, metrics: &Metrics) {
        loop {
            let now = Instant::now();
            self.0
                .lock()
                .expect("egress sampler")
                .observe(now, metrics.wire_bytes());
            // Start from the actual reading. Catch-up ticks after a stall would
            // manufacture short windows and inflate the peak.
            sleep_until(now + WINDOW).await;
        }
    }

    pub(super) fn take(&self) -> (Option<u64>, usize) {
        self.0.lock().expect("egress sampler").take(Instant::now())
    }
}

#[derive(Default)]
struct Sampler {
    baseline: Option<(Instant, u64)>,
    windows: VecDeque<(Instant, u64)>,
}

impl Sampler {
    fn observe(&mut self, now: Instant, bytes: u64) {
        let Some((start, before)) = self.baseline.replace((now, bytes)) else {
            return;
        };
        let Some(delta) = bytes.checked_sub(before) else {
            self.windows.clear();
            return;
        };
        let elapsed = now.duration_since(start);
        if !(WINDOW..=MAX_WINDOW).contains(&elapsed) {
            return;
        }
        let bits = u128::from(delta) * u128::from(u8::BITS);
        let bps = (bits * Duration::from_secs(1).as_nanos()).div_ceil(elapsed.as_nanos());
        self.expire(now);
        self.windows
            .push_back((now, u64::try_from(bps).unwrap_or(u64::MAX)));
    }

    // A prolonged authority backoff must neither grow memory nor attribute
    // a stale burst to the recovery heartbeat.
    fn expire(&mut self, now: Instant) {
        while self
            .windows
            .front()
            .is_some_and(|(at, _)| now.duration_since(*at) >= MAX_AGE)
        {
            self.windows.pop_front();
        }
    }

    fn take(&mut self, now: Instant) -> (Option<u64>, usize) {
        self.expire(now);
        let count = self.windows.len();
        // A timed-out status may already have committed. Assign each completed
        // window to one attempt, leaving the in-progress window uninterrupted.
        (self.windows.drain(..).map(|(_, bps)| bps).max(), count)
    }
}

#[cfg(test)]
#[path = "egress_tests.rs"]
mod tests;
