use super::*;
use crate::storage::node_control::{NextUsageBatch, OVERSIZED_USAGE_BATCH_REASON};
use windshare_relay_access::usage::{
    DayIntervalMs, MAX_RECORD_INTERVALS, MAX_REPORT_BYTES, USAGE_DOMAIN, UsageRecord,
};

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

    let signals = crate::node::usage::sync::SyncSignals::default();
    let mut schedule = harness.schedule();

    // Two successful batches must not wake a later rejected submission at the status beat.
    harness.step(&mut schedule, &signals, 0).await;
    assert_eq!(schedule.next_status(), harness.at(60));

    // t=10s: batch 2 succeeds inside the 60s window, advancing authority and local cursor to 2.
    harness.step(&mut schedule, &signals, 10).await;
    assert_eq!(schedule.usage_attempts(), 0);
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

    let signals = crate::node::usage::sync::SyncSignals::default();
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
async fn healthy_drain_cannot_bypass_a_rate_limited_status_heartbeat() {
    let mut mock = MockAuthority::new(crate::node::now().unsigned_abs());
    mock.status_response = MockResponse::Error(StatusCode::TOO_MANY_REQUESTS, Some("120"));
    let harness = TestHarness::start(mock, true).await;
    enqueue_batches(&harness, 2);
    let signals = SyncSignals::default();
    let mut schedule = harness.schedule();
    harness.step(&mut schedule, &signals, 0).await;
    harness.step(&mut schedule, &signals, 10).await;
    assert_eq!(schedule.next_usage(), None);
    assert_eq!(schedule.next_status(), harness.at(120));
    assert_eq!(
        harness.state.lock().unwrap().events,
        ["usage", "status", "usage"]
    );
}

#[tokio::test]
async fn recovering_status_and_cursor_progress_cannot_shorten_usage_retry_after() {
    let mut mock = MockAuthority::new(crate::node::now().unsigned_abs());
    mock.usage_response = MockResponse::Error(StatusCode::SERVICE_UNAVAILABLE, Some("120"));
    mock.status_response = MockResponse::Error(StatusCode::SERVICE_UNAVAILABLE, None);
    let harness = TestHarness::start(mock, true).await;
    enqueue_batches(&harness, 1);
    let signals = SyncSignals::default();
    let mut schedule = harness.schedule();
    harness.step(&mut schedule, &signals, 0).await;
    {
        let mut authority = harness.state.lock().unwrap();
        authority.status_response = MockResponse::Ok;
        authority.acknowledged_seq = 1;
        authority.usage_response = MockResponse::Ok;
    }
    harness.step(&mut schedule, &signals, 60).await;
    assert_eq!(schedule.next_usage(), Some(harness.at(120)));
    harness.step(&mut schedule, &signals, 120).await;
    assert_eq!(schedule.next_usage(), None);
    assert!(!harness.store.has_pending_usage(harness.issuer).unwrap());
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

    let signals = crate::node::usage::sync::SyncSignals::default();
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

#[tokio::test]
async fn usage_conflict_quarantines_head_batch_advances_cursor_and_drains_following_usage() {
    let mut mock = MockAuthority::new(crate::node::now().unsigned_abs());
    mock.acknowledged_seq = 6;
    mock.usage_response = MockResponse::Conflict(6);
    let harness = TestHarness::start(mock, false).await;

    // Simulate a 1-batch-behind backup restore: local cursor is 5 while authority already
    // acknowledged a different batch at seq=6, and local outbox has two unstamped batches.
    harness.store.sync_usage_cursor(harness.issuer, 5).unwrap();
    enqueue_batches(&harness, 2);

    let signals = crate::node::usage::sync::SyncSignals::default();
    let mut schedule = harness.schedule();

    // Beat 0: first batch stamps seq=6, receives signed UsageConflict(6), quarantines it,
    // advances local cursor to 6, and resumes healthy draining.
    harness.step(&mut schedule, &signals, 0).await;
    assert_eq!(schedule.usage_attempts(), 0);
    assert_eq!(schedule.next_usage(), Some(harness.at(5)));
    assert_eq!(schedule.next_status(), harness.at(60));
    assert_eq!(
        harness.state.lock().unwrap().events,
        vec!["usage", "status"]
    );

    let sql = rusqlite::Connection::open(&harness.db_path).unwrap();
    let (reason, seq): (String, Option<i64>) = sql
        .query_row(
            "SELECT reason,seq FROM usage_outbox_quarantine",
            [],
            |row| Ok((row.get(0)?, row.get(1)?)),
        )
        .unwrap();
    assert_eq!(
        reason,
        crate::storage::node_control::USAGE_SEQUENCE_CONFLICT_REASON
    );
    assert_eq!(seq, Some(6));
    drop(sql);

    // The second batch can now stamp seq=7.
    harness.state.lock().unwrap().usage_response = MockResponse::Ok;
    harness.step(&mut schedule, &signals, 5).await;
    assert_eq!(schedule.next_usage(), None);
    assert_eq!(harness.state.lock().unwrap().acknowledged_seq, 7);
    let node = harness.reporter.signing_key.verifying_key().to_bytes();
    assert_eq!(
        harness
            .store
            .next_usage_batch(harness.issuer, node)
            .unwrap(),
        NextUsageBatch::Empty
    );
}

#[tokio::test]
async fn mismatched_usage_conflict_sequence_does_not_quarantine_or_advance_cursor() {
    let mut mock = MockAuthority::new(crate::node::now().unsigned_abs());
    mock.acknowledged_seq = 5;
    mock.usage_response = MockResponse::Conflict(9);
    let harness = TestHarness::start(mock, false).await;

    harness.store.sync_usage_cursor(harness.issuer, 5).unwrap();
    enqueue_batches(&harness, 1);

    let signals = crate::node::usage::sync::SyncSignals::default();
    let mut schedule = harness.schedule();

    // Beat 0: seq=6 receives UsageConflict(9) -> treated as transient error, not quarantined.
    harness.step(&mut schedule, &signals, 0).await;
    assert_eq!(schedule.usage_attempts(), 1);
    assert_eq!(schedule.next_usage(), Some(harness.at(10)));

    let sql = rusqlite::Connection::open(&harness.db_path).unwrap();
    let quarantined: i64 = sql
        .query_row("SELECT COUNT(*) FROM usage_outbox_quarantine", [], |row| {
            row.get(0)
        })
        .unwrap();
    assert_eq!(quarantined, 0);
    drop(sql);

    let node = harness.reporter.signing_key.verifying_key().to_bytes();
    let NextUsageBatch::Ready(still_queued) = harness
        .store
        .next_usage_batch(harness.issuer, node)
        .unwrap()
    else {
        panic!("expected batch to remain queued after mismatched conflict seq");
    };
    assert_eq!(still_queued.seq.get(), 6);
}

#[tokio::test]
async fn usage_conflict_wakes_backed_off_status_heartbeat() {
    let mut mock = MockAuthority::new(crate::node::now().unsigned_abs());
    mock.acknowledged_seq = 5;
    mock.usage_response = MockResponse::Error(StatusCode::SERVICE_UNAVAILABLE, None);
    mock.status_response = MockResponse::Error(StatusCode::SERVICE_UNAVAILABLE, None);
    let harness = TestHarness::start(mock, false).await;

    harness.store.sync_usage_cursor(harness.issuer, 5).unwrap();
    enqueue_batches(&harness, 1);

    let signals = crate::node::usage::sync::SyncSignals::default();
    let rx = signals.blocks.subscribe();
    let mut schedule = harness.schedule();

    // Beat 0: both usage (+10s) and status (+60s) back off on outage.
    harness.step(&mut schedule, &signals, 0).await;
    assert_eq!(schedule.next_usage(), Some(harness.at(10)));
    assert_eq!(schedule.next_status(), harness.at(60));

    // At t=10s authority recovers, returning signed UsageConflict(6) for the conflicting seq=6.
    // Verified conflict proves reachability and immediately wakes the backed-off status heartbeat.
    {
        let mut guard = harness.state.lock().unwrap();
        guard.acknowledged_seq = 6;
        guard.usage_response = MockResponse::Conflict(6);
        guard.status_response = MockResponse::Ok;
        guard.block_version = 4;
    }
    harness.step(&mut schedule, &signals, 10).await;
    assert_eq!(schedule.usage_attempts(), 0);
    assert_eq!(schedule.status_attempts(), 0);
    assert_eq!(schedule.next_usage(), None);
    assert_eq!(schedule.next_status(), harness.at(70));
    assert_eq!(
        *rx.borrow(),
        StatusSignal {
            target: SyncTarget::Enrolled(4),
            authority_recoveries: 1,
        }
    );
}

fn oversized_valid_records(wall_now: u64) -> Vec<UsageRecord> {
    let intervals: Vec<_> = (0..u32::try_from(MAX_RECORD_INTERVALS).unwrap())
        .map(|i| DayIntervalMs(2 * i, 2 * i + 1))
        .collect();
    let day = (wall_now / DAY_SECONDS).saturating_sub(1);
    let records: Vec<_> = (1u8..=12)
        .map(|account| UsageRecord {
            account: [account; 16],
            day,
            bytes: 128,
            priority_intervals: intervals.clone(),
        })
        .collect();
    assert!(records.iter().all(|record| record.valid(wall_now)));
    assert!(serde_json::to_vec(&records).unwrap().len() > MAX_REPORT_BYTES);
    records
}

#[tokio::test]
async fn post_classifies_local_oversized_request_as_rejected_without_sending_http() {
    let mock = MockAuthority::new(crate::node::now().unsigned_abs());
    let harness = TestHarness::start(mock, true).await;
    let node = harness.reporter.signing_key.verifying_key().to_bytes();
    let oversized_batch = Batch {
        id: [4; 16],
        node,
        issuer: harness.issuer,
        created_at: harness.wall_now,
        body: ReportBody::Usage {
            seq: std::num::NonZeroU64::new(1).unwrap(),
            records: oversized_valid_records(harness.wall_now),
        },
    };

    let error = harness
        .reporter
        .post("/v1/node/usage", USAGE_DOMAIN, &oversized_batch)
        .await
        .unwrap_err();
    assert_eq!(error.class, FailureClass::Rejected);
    assert_eq!(error.status, None);
    assert_eq!(error.retry_after, None);
    assert_eq!(harness.state.lock().unwrap().events, Vec::<&str>::new());
}

#[tokio::test]
async fn oversized_outbox_row_is_quarantined_and_does_not_deadlock_reporting_loop() {
    let mock = MockAuthority::new(crate::node::now().unsigned_abs());
    let harness = TestHarness::start(mock, true).await;
    let node = harness.reporter.signing_key.verifying_key().to_bytes();

    let oversized_json = serde_json::to_vec(&oversized_valid_records(harness.wall_now)).unwrap();
    let sql = rusqlite::Connection::open(&harness.db_path).unwrap();
    sql.execute(
        "INSERT INTO usage_outbox (issuer,node,created_at,records,seq,batch_id)
         VALUES(?1,?2,?3,?4,NULL,NULL)",
        rusqlite::params![
            harness.issuer.as_slice(),
            node.as_slice(),
            i64::try_from(harness.wall_now).unwrap(),
            &oversized_json,
        ],
    )
    .unwrap();
    drop(sql);
    enqueue_batches(&harness, 1);

    let signals = crate::node::usage::sync::SyncSignals::default();
    let mut schedule = harness.schedule();
    harness.step(&mut schedule, &signals, 0).await;

    assert_eq!(schedule.usage_attempts(), 0);
    assert_eq!(schedule.next_usage(), None);
    assert_eq!(harness.state.lock().unwrap().acknowledged_seq, 1);

    let sql = rusqlite::Connection::open(&harness.db_path).unwrap();
    let (reason, seq): (String, Option<i64>) = sql
        .query_row(
            "SELECT reason,seq FROM usage_outbox_quarantine",
            [],
            |row| Ok((row.get(0)?, row.get(1)?)),
        )
        .unwrap();
    assert_eq!(reason, OVERSIZED_USAGE_BATCH_REASON);
    assert_eq!(seq, None);
}
