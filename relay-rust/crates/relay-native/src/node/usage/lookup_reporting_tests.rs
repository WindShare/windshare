use super::*;
use crate::node::usage::reporting::{FixedClock, ReportSchedule};
use futures_util::FutureExt;
use std::time::Duration;
use tokio::time::Instant;
use windshare_relay_access::usage::STATUS_BATCH_ENTRIES;

#[tokio::test]
async fn lookup_batches_follow_arrival_order_and_send_sorted_ids() {
    let now = crate::node::now().unsigned_abs();
    let state = Arc::new(Mutex::new(FakeAuthority::new(now, 1024, false)));
    let (url, server) = spawn_fake_authority(Arc::clone(&state)).await;
    let dir = tempfile::tempdir().unwrap();
    let (reporter, _, _) = cycle_reporter(dir.path(), &state.lock().unwrap(), url, None);
    let issuer = reporter.authority.issuer().unwrap();
    let requests = &reporter.node.usage.lookups;
    let ids: Vec<_> = (1..=STATUS_BATCH_ENTRIES + 2)
        .map(|id| (id as u128).to_be_bytes())
        .collect();
    for &account in ids[1..].iter().rev() {
        requests.enqueue(issuer, account);
    }
    let signals = sync::SyncSignals::default();
    let start = Instant::now();
    let mut schedule = ReportSchedule::new(start);
    reporter
        .step_reports(&mut schedule, &signals, &FixedClock::new(start, now))
        .await;
    let first = schedule.next_lookup().unwrap();
    let usage = reporter.node.usage.clone();
    let newcomer = ids[0];
    let inflight = ids[2];
    state.lock().unwrap().on_request = Some(Box::new(move |kind| {
        if kind == "lookup" {
            usage.lookups.enqueue(issuer, inflight);
            usage.lookups.enqueue(issuer, newcomer);
        }
    }));
    reporter
        .step_reports(&mut schedule, &signals, &FixedClock::new(first, now))
        .await;
    state.lock().unwrap().on_request = None;
    assert_eq!(requests.pending_len(), 2);
    let second = first + Duration::from_secs(6);
    assert_eq!(schedule.next_lookup(), Some(second));
    reporter
        .step_reports(&mut schedule, &signals, &FixedClock::new(second, now))
        .await;
    assert_eq!(state.lock().unwrap().lookup_batches, [&ids[2..], &ids[..2]]);
    assert!(!requests.has_pending());
    assert_eq!(schedule.next_lookup(), None);
    server.abort();
}

#[tokio::test]
async fn fully_cached_batch_rearms_the_remainder_without_a_network_cooldown() {
    use windshare_relay_access::entitlement::{Entitlement, expires_at};
    let now = crate::node::now().unsigned_abs();
    let state = Arc::new(Mutex::new(FakeAuthority::new(now, 1024, false)));
    let (url, server) = spawn_fake_authority(Arc::clone(&state)).await;
    let dir = tempfile::tempdir().unwrap();
    let (reporter, _, _) = cycle_reporter(dir.path(), &state.lock().unwrap(), url, None);
    let issuer = reporter.authority.issuer().unwrap();
    let requests = &reporter.node.usage.lookups;
    let cached = Entitlement {
        version: 1,
        day: now / DAY_SECONDS,
        valid_until: expires_at(now),
        remaining_bytes: 1024,
        remaining_priority_seconds: 60,
    };
    for id in 1..=STATUS_BATCH_ENTRIES {
        let account = (id as u128).to_be_bytes();
        requests.enqueue(issuer, account);
        assert!(reporter.node.access.refresh(issuer, account, cached, now));
    }
    let missing = [1; 16];
    requests.enqueue(issuer, missing);
    assert_eq!(requests.wake.notified().now_or_never(), Some(()));
    let signals = sync::SyncSignals::default();
    let start = Instant::now();
    let mut schedule = ReportSchedule::new(start);
    reporter
        .step_reports(&mut schedule, &signals, &FixedClock::new(start, now))
        .await;
    let first = schedule.next_lookup().unwrap();
    reporter
        .step_reports(&mut schedule, &signals, &FixedClock::new(first, now))
        .await;
    assert_eq!(state.lock().unwrap().order, ["status"]);
    let next = first + Duration::from_millis(150);
    assert_eq!(schedule.next_deadline(), next);
    reporter
        .step_reports(&mut schedule, &signals, &FixedClock::new(next, now))
        .await;
    assert_eq!(state.lock().unwrap().lookup_batches, [vec![missing]]);
    assert!(!requests.has_pending());
    assert_eq!(schedule.next_lookup(), None);
    server.abort();
}
