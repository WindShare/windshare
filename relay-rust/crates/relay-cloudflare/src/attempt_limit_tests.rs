use super::*;
use std::{cell::RefCell, collections::HashMap};

#[derive(Default)]
struct MemoryStore {
    rows: RefCell<HashMap<String, AttemptWindow>>,
    writes: RefCell<usize>,
}

impl MemoryStore {
    fn get(&self, scope: &str) -> Option<AttemptWindow> {
        self.rows.borrow().get(&format!("attempt:{scope}")).copied()
    }

    fn writes(&self) -> usize {
        *self.writes.borrow()
    }
}

impl AttemptStore for MemoryStore {
    type Error = &'static str;

    fn get_attempts(&self, key: &str) -> Result<Option<AttemptWindow>, Self::Error> {
        Ok(self.rows.borrow().get(key).copied())
    }

    fn put_attempts(&self, key: &str, window: &AttemptWindow) -> Result<(), Self::Error> {
        *self.writes.borrow_mut() += 1;
        self.rows.borrow_mut().insert(key.to_owned(), *window);
        Ok(())
    }
}

#[test]
fn remaining_window_decreases_as_time_advances_and_resets_at_expiry() {
    let store = MemoryStore::default();
    let start = 1_000_000;
    let limits = [("login:global", 10), ("login:src-a", 2)];

    assert_eq!(
        consume_attempt_limits(&store, &limits, start),
        Ok(RateLimitOutcome::Allowed)
    );
    assert_eq!(
        consume_attempt_limits(&store, &limits, start + 5_000),
        Ok(RateLimitOutcome::Allowed)
    );
    let writes_before_limit = store.writes();

    // Window started at `start`, so remaining time counts down from `start + ATTEMPT_WINDOW_MS`.
    assert_eq!(
        consume_attempt_limits(&store, &limits, start + 60_000),
        Ok(RateLimitOutcome::Limited {
            retry_after_ms: ATTEMPT_WINDOW_MS - 60_000,
        })
    );
    assert_eq!(
        consume_attempt_limits(&store, &limits, start + ATTEMPT_WINDOW_MS - 1),
        Ok(RateLimitOutcome::Limited { retry_after_ms: 1 })
    );
    // Refusals must not charge either bucket or extend the window.
    assert_eq!(store.writes(), writes_before_limit);
    assert_eq!(
        store.get("login:global"),
        Some(AttemptWindow {
            count: 2,
            expires_at: start + ATTEMPT_WINDOW_MS,
        })
    );
    assert_eq!(
        store.get("login:src-a"),
        Some(AttemptWindow {
            count: 2,
            expires_at: start + ATTEMPT_WINDOW_MS,
        })
    );

    // At the exact expiry instant the old window lapses and a fresh window opens.
    let reset = start + ATTEMPT_WINDOW_MS;
    assert_eq!(
        consume_attempt_limits(&store, &limits, reset),
        Ok(RateLimitOutcome::Allowed)
    );
    assert_eq!(
        store.get("login:src-a"),
        Some(AttemptWindow {
            count: 1,
            expires_at: reset + ATTEMPT_WINDOW_MS,
        })
    );
}

#[test]
fn limited_source_does_not_drain_global_bucket_and_other_sources_remain_allowed() {
    let store = MemoryStore::default();
    let start = 500_000;

    for step in 0..2 {
        assert_eq!(
            consume_attempt_limits(
                &store,
                &[("login:global", 4), ("login:noisy", 2)],
                start + step * 1_000,
            ),
            Ok(RateLimitOutcome::Allowed)
        );
    }

    for retry in 0..5 {
        assert_eq!(
            consume_attempt_limits(
                &store,
                &[("login:global", 4), ("login:noisy", 2)],
                start + 10_000 + retry * 1_000,
            ),
            Ok(RateLimitOutcome::Limited {
                retry_after_ms: ATTEMPT_WINDOW_MS - (10_000 + retry * 1_000),
            })
        );
    }

    assert_eq!(store.get("login:global").unwrap().count, 2);
    assert_eq!(
        consume_attempt_limits(
            &store,
            &[("login:global", 4), ("login:owner", 2)],
            start + 20_000,
        ),
        Ok(RateLimitOutcome::Allowed)
    );
    assert_eq!(store.get("login:global").unwrap().count, 3);
    assert_eq!(store.get("login:owner").unwrap().count, 1);
}

#[test]
fn simultaneous_bucket_exhaustion_reports_longest_remaining_window() {
    let store = MemoryStore::default();
    let t0 = 2_000_000;
    let global_expires = t0 + ATTEMPT_WINDOW_MS;

    // Seed global window at t0 via another source (uses 1 of 3 global attempts).
    assert_eq!(
        consume_attempt_limits(&store, &[("login:global", 3), ("login:other", 5)], t0),
        Ok(RateLimitOutcome::Allowed)
    );

    // At t1 (14 minutes later), src-b opens its own 15-minute window and exhausts both
    // its own 2-attempt limit and the remaining 2 global attempts.
    let t1 = t0 + 14 * 60 * 1_000;
    let source_expires = t1 + ATTEMPT_WINDOW_MS;
    assert_eq!(
        consume_attempt_limits(&store, &[("login:global", 3), ("login:src-b", 2)], t1),
        Ok(RateLimitOutcome::Allowed)
    );
    assert_eq!(
        consume_attempt_limits(
            &store,
            &[("login:global", 3), ("login:src-b", 2)],
            t1 + 1_000,
        ),
        Ok(RateLimitOutcome::Allowed)
    );

    // At t1 + 2s, global has 58s left while src-b has 14m58s left.
    // Even though global appears first in `limits`, retry_after_ms must wait for src-b too.
    let check_at = t1 + 2_000;
    let writes_before = store.writes();
    assert_eq!(
        consume_attempt_limits(&store, &[("login:global", 3), ("login:src-b", 2)], check_at,),
        Ok(RateLimitOutcome::Limited {
            retry_after_ms: source_expires - check_at,
        })
    );
    assert_eq!(store.writes(), writes_before);

    // Reversing bucket order yields the exact same maximum remaining window.
    assert_eq!(
        consume_attempt_limits(&store, &[("login:src-b", 2), ("login:global", 3)], check_at,),
        Ok(RateLimitOutcome::Limited {
            retry_after_ms: source_expires - check_at,
        })
    );

    // After global expires, src-b is still blocked for its remaining time; once src-b expires too,
    // the request succeeds.
    assert_eq!(
        consume_attempt_limits(
            &store,
            &[("login:global", 3), ("login:src-b", 2)],
            global_expires,
        ),
        Ok(RateLimitOutcome::Limited {
            retry_after_ms: source_expires - global_expires,
        })
    );
    assert_eq!(
        consume_attempt_limits(
            &store,
            &[("login:global", 3), ("login:src-b", 2)],
            source_expires,
        ),
        Ok(RateLimitOutcome::Allowed)
    );
}

#[test]
fn persisted_attempt_window_json_shape_matches_access_entries_schema() {
    let window = AttemptWindow {
        count: 5,
        expires_at: 9_876_543_210,
    };
    let encoded = serde_json::to_value(window).unwrap();
    assert_eq!(
        encoded,
        serde_json::json!({"count": 5, "expires_at": 9_876_543_210_u64})
    );
    let decoded: AttemptWindow = serde_json::from_value(encoded).unwrap();
    assert_eq!(decoded, window);
}
