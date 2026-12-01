use super::*;
use crate::storage::node_control::NextUsageBatch;
use windshare_relay_access::usage::UsageRecord;

fn enqueue_batches(harness: &TestHarness, count: usize) {
    let node = harness.reporter.signing_key.verifying_key().to_bytes();
    let chunks: Vec<_> = (0..count)
        .map(|_| {
            vec![UsageRecord {
                account: [9; 16],
                day: harness.wall_now / DAY_SECONDS,
                bytes: 128,
                priority_intervals: Vec::new(),
            }]
        })
        .collect();
    harness
        .store
        .enqueue_usage(harness.issuer, node, harness.wall_now, &chunks)
        .unwrap();
}

#[tokio::test]
async fn status_does_not_wake_rejected_usage_after_self_acknowledged_batch_in_same_window() {
    let mock = MockAuthority::new(crate::node::now().unsigned_abs());
    let harness = TestHarness::start(mock, true).await;
    enqueue_batches(&harness, 3);

    let (signals, _rx) = watch::channel(StatusSignal::default());
    let mut schedule = harness.schedule();

    // t=0: batch 1 succeeds (next drain at +10s) and healthy status observes seq=1 (+60s).
    harness.step(&mut schedule, &signals, 0).await;
    assert_eq!(schedule.next_usage(), Some(harness.at(10)));
    assert_eq!(schedule.next_status(), harness.at(60));

    // t=10s: batch 2 succeeds inside the 60s window, advancing authority and local cursor to 2.
    harness.step(&mut schedule, &signals, 10).await;
    assert_eq!(schedule.usage_attempts(), 0);
    assert_eq!(schedule.next_usage(), Some(harness.at(20)));
    assert_eq!(harness.state.lock().unwrap().acknowledged_seq, 2);

    // t=20s: batch 3 fails with 400 Rejected -> backs off +60s to t=80s.
    harness.state.lock().unwrap().usage_response =
        MockResponse::Error(StatusCode::BAD_REQUEST, None);
    harness.step(&mut schedule, &signals, 20).await;
    assert_eq!(schedule.usage_attempts(), 1);
    assert_eq!(schedule.next_usage(), Some(harness.at(80)));

    // t=60s: healthy status reports seq=2, which matches the durable cursor already advanced by
    // batch 2 -> must not misclassify as an external cursor advance or reset usage backoff.
    harness.step(&mut schedule, &signals, 60).await;
    assert_eq!(schedule.usage_attempts(), 1);
    assert_eq!(schedule.next_usage(), Some(harness.at(80)));
    assert_eq!(
        harness.state.lock().unwrap().events,
        vec!["usage", "status", "usage", "usage", "status"]
    );
}

#[tokio::test]
async fn status_does_not_override_retry_after_after_self_acknowledged_batch_in_same_window() {
    let mock = MockAuthority::new(crate::node::now().unsigned_abs());
    let harness = TestHarness::start(mock, true).await;
    enqueue_batches(&harness, 3);

    let (signals, _rx) = watch::channel(StatusSignal::default());
    let mut schedule = harness.schedule();

    harness.step(&mut schedule, &signals, 0).await;
    harness.step(&mut schedule, &signals, 10).await;

    // t=20s: batch 3 receives 429 Retry-After: 120 -> backs off until t=140s.
    harness.state.lock().unwrap().usage_response =
        MockResponse::Error(StatusCode::TOO_MANY_REQUESTS, Some("120"));
    harness.step(&mut schedule, &signals, 20).await;
    assert_eq!(schedule.usage_attempts(), 1);
    assert_eq!(schedule.next_usage(), Some(harness.at(140)));

    // t=60s: routine healthy status observing seq=2 must keep the 429 Retry-After deadline intact.
    harness.step(&mut schedule, &signals, 60).await;
    assert_eq!(schedule.usage_attempts(), 1);
    assert_eq!(schedule.next_usage(), Some(harness.at(140)));
}

#[tokio::test]
async fn beat_zero_status_cursor_advance_immediately_unblocks_stale_stamped_batch() {
    let mut mock = MockAuthority::new(crate::node::now().unsigned_abs());
    mock.acknowledged_seq = 7;
    mock.usage_response = MockResponse::Error(StatusCode::BAD_REQUEST, None);
    let harness = TestHarness::start(mock, false).await;

    // Simulate a node restarted from an older database whose cursor is at 5 with seq=6 stamped.
    harness.store.sync_usage_cursor(harness.issuer, 5).unwrap();
    enqueue_batches(&harness, 2);
    let node = harness.reporter.signing_key.verifying_key().to_bytes();
    let NextUsageBatch::Ready(stamped) = harness
        .store
        .next_usage_batch(harness.issuer, node)
        .unwrap()
    else {
        panic!("expected stamped seq=6 batch");
    };
    assert_eq!(stamped.seq.get(), 6);

    let (signals, _rx) = watch::channel(StatusSignal::default());
    let mut schedule = harness.schedule();

    // Beat 0: seq=6 is rejected with 400, then Status in the same beat advances the durable cursor
    // from 5 to 7 -> resets usage backoff immediately without waiting a full 60s cycle.
    harness.step(&mut schedule, &signals, 0).await;
    assert_eq!(schedule.usage_attempts(), 0);
    assert_eq!(schedule.next_usage(), Some(harness.at(0)));

    // Immediate retry quarantines superseded seq=6, stamps the remaining batch at seq=8, and delivers it.
    harness.state.lock().unwrap().usage_response = MockResponse::Ok;
    harness.step(&mut schedule, &signals, 0).await;
    assert_eq!(schedule.next_usage(), None);
    assert_eq!(harness.state.lock().unwrap().acknowledged_seq, 8);
    assert_eq!(
        harness
            .store
            .next_usage_batch(harness.issuer, node)
            .unwrap(),
        NextUsageBatch::Empty
    );
}
