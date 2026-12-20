//! Fixed-window multi-bucket attempt limits for Cloudflare console endpoints.
//!
//! Kept free of `worker` I/O so native `cargo test` exercises the exact same
//! multi-bucket admission, non-charging refusal, and remaining-window logic.

use serde::{Deserialize, Serialize};

pub const ATTEMPT_WINDOW_MS: u64 = 15 * 60 * 1_000;

#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize, Deserialize)]
pub struct AttemptWindow {
    pub count: u32,
    pub expires_at: u64,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum RateLimitOutcome {
    Allowed,
    Limited { retry_after_ms: u64 },
}

pub trait AttemptStore {
    type Error;

    fn get_attempts(&self, key: &str) -> Result<Option<AttemptWindow>, Self::Error>;
    fn put_attempts(&self, key: &str, window: &AttemptWindow) -> Result<(), Self::Error>;
}

/// Evaluates all `limits` buckets at `now` and charges every bucket only when all pass.
///
/// When any bucket is exhausted, writes nothing (so a rate-limited source cannot
/// drain global capacity) and reports the longest remaining window across all
/// exhausted buckets so retrying after `retry_after_ms` clears every blocking bucket.
pub fn consume_attempt_limits<S: AttemptStore>(
    store: &S,
    limits: &[(&str, u32)],
    now: u64,
) -> Result<RateLimitOutcome, S::Error> {
    let mut pending = Vec::with_capacity(limits.len());
    let mut max_retry_after_ms: Option<u64> = None;

    for &(scope, limit) in limits {
        let key = format!("attempt:{scope}");
        let window = store
            .get_attempts(&key)?
            .filter(|attempts| attempts.expires_at > now)
            .unwrap_or_else(|| AttemptWindow {
                count: 0,
                expires_at: now.saturating_add(ATTEMPT_WINDOW_MS),
            });
        if window.count >= limit {
            let remaining = window.expires_at.saturating_sub(now).max(1);
            max_retry_after_ms =
                Some(max_retry_after_ms.map_or(remaining, |current| current.max(remaining)));
        } else if max_retry_after_ms.is_none() {
            pending.push((key, window));
        }
    }

    if let Some(retry_after_ms) = max_retry_after_ms {
        return Ok(RateLimitOutcome::Limited { retry_after_ms });
    }

    for (key, mut window) in pending {
        window.count += 1;
        store.put_attempts(&key, &window)?;
    }

    Ok(RateLimitOutcome::Allowed)
}

#[cfg(test)]
#[path = "attempt_limit_tests.rs"]
mod tests;
