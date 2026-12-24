use super::*;
use crate::node::usage::{
    lookup::{LookupAction, LookupSchedule},
    reporting::FixedClock,
};
use std::time::Duration;
use tokio::time::Instant;
use windshare_relay_access::{
    entitlement::{Allowance, DAY_SECONDS},
    usage::{DayIntervalMs, MAX_REPORT_BYTES, MAX_USAGE_SEQ, USAGE_BATCH_ENTRIES},
};

#[tokio::test]
async fn status_clears_local_service_only_after_the_local_outbox_drains() {
    use windshare_relay_access::entitlement::{Class, DEFAULT_DAILY_PRIORITY_SECONDS};
    use windshare_relay_core::identifiers::ShareId;

    let now = crate::node::now().unsigned_abs();
    let state = Arc::new(Mutex::new(FakeAuthority::new(now, 1_024, false)));
    let (url, server) = spawn_fake_authority(Arc::clone(&state)).await;
    let dir = tempfile::tempdir().unwrap();
    let (reporter, store, attribution) =
        cycle_reporter(dir.path(), &state.lock().unwrap(), url, None);
    let Attribution::Account {
        issuer, account, ..
    } = attribution
    else {
        unreachable!()
    };
    let _resident = reporter
        .node
        .access
        .reserve(
            ShareId::new([7; 12]).unwrap(),
            attribution,
            crate::test_support::LOCAL_SOURCE,
        )
        .unwrap();
    let governor = &reporter.node.governor;
    let day = now / DAY_SECONDS;
    let duration_ms = DEFAULT_DAILY_PRIORITY_SECONDS * MILLIS_PER_SECOND;
    let node = reporter.signing_key.verifying_key().to_bytes();
    // An earlier process left an unacknowledged report for the same account.
    store
        .enqueue_usage(
            issuer,
            node,
            now + DEFAULT_DAILY_PRIORITY_SECONDS,
            &[vec![UsageRecord {
                account,
                day,
                bytes: 0,
                priority_intervals: vec![DayIntervalMs(0, u32::try_from(duration_ms).unwrap())],
            }]],
        )
        .unwrap();
    reporter.refresh().await.unwrap();
    assert_eq!(governor.test_class(attribution, now), Class::Priority);
    governor.test_record_service(PrioritySpan {
        account,
        start_ms: day * DAY_MILLIS,
        end_ms: day * DAY_MILLIS + duration_ms,
    });
    reporter
        .flush(FlushMode::Due, now, crate::node::now)
        .await
        .unwrap();
    reporter.retry().await.unwrap();
    reporter.refresh().await.unwrap();
    assert_eq!(governor.test_class(attribution, now), Class::Standard);

    state.lock().unwrap().fail_usage = true;
    assert!(reporter.retry().await.is_err());
    reporter.refresh().await.unwrap();
    assert_eq!(governor.test_class(attribution, now), Class::Standard);
    state.lock().unwrap().fail_usage = false;
    reporter.retry().await.unwrap();
    // UsageReceived carries no balance; local exhaustion holds until Status
    // confirms the authority kept the same balance after the outbox drained.
    assert_eq!(governor.test_class(attribution, now), Class::Standard);
    reporter.refresh().await.unwrap();
    assert_eq!(governor.test_class(attribution, now), Class::Priority);
    server.abort();
}

#[tokio::test]
async fn interval_only_flush_survives_clock_rollback_and_restore_unions_concurrent_work() {
    let now = crate::node::now().unsigned_abs();
    let authority = FakeAuthority::new(now, 1024, false);
    let dir = tempfile::tempdir().unwrap();
    let (reporter, store, attribution) =
        cycle_reporter(dir.path(), &authority, "http://localhost".into(), None);
    let Attribution::Account {
        issuer, account, ..
    } = attribution
    else {
        unreachable!()
    };
    let collector = &reporter.node.usage;
    let midnight = DAY_SECONDS * (now / DAY_SECONDS);
    let span = |start_ms, end_ms| PrioritySpan {
        account,
        start_ms,
        end_ms,
    };
    let boundary = midnight * 1_000;
    collector.record_priority(&[span(boundary - 125, boundary + 1_250)]);
    let drained = collector.drain_due(midnight).ready;
    assert_eq!(drained.len(), 2);
    collector.record_priority(&[
        span(boundary + 2_000, boundary + 2_750),
        span(boundary + 1_000, boundary + 2_250),
    ]);
    collector.restore(drained);
    reporter
        .flush(FlushMode::Due, midnight - 30, || {
            i64::try_from(midnight - 30).unwrap()
        })
        .await
        .unwrap();
    store.sync_usage_cursor(issuer, 0).unwrap();
    let node = reporter.signing_key.verifying_key().to_bytes();
    let NextUsageBatch::Ready(pending) = store.next_usage_batch(issuer, node).unwrap() else {
        panic!("expected flushed priority usage batch");
    };
    let batch = pending.batch;
    assert!(batch.valid());
    assert_eq!(batch.created_at, midnight + 3);
    let ReportBody::Usage { records, .. } = batch.body else {
        unreachable!()
    };
    assert_eq!(
        records[0].priority_intervals,
        [DayIntervalMs(86_399_875, 86_400_000)]
    );
    assert_eq!(records[1].priority_intervals, [DayIntervalMs(0, 2_750)]);
    assert!(records.iter().all(|r| r.bytes == 0));
}

#[test]
fn oversized_account_days_fit_after_worst_case_outbox_stamping() {
    let directory = tempfile::tempdir().unwrap();
    let store = usage_store(&directory.path().join("usage.db"));
    let issuer = [254; 32];
    let node = [255; 32];
    let intervals: Vec<_> = (0..43_200)
        .map(|i| DayIntervalMs(i * 2_000, i * 2_000 + 1_000))
        .collect();
    let record = UsageRecord {
        account: [255; 16],
        day: 0,
        bytes: u64::MAX,
        priority_intervals: intervals.clone(),
    };
    let chunks = crate::storage::usage_batch::Budget::new(issuer, node, DAY_SECONDS)
        .unwrap()
        .split(vec![record])
        .unwrap();
    assert!(chunks.len() > 1);
    let start = MAX_USAGE_SEQ - u64::try_from(chunks.len()).unwrap();
    store.sync_usage_cursor(issuer, start).unwrap();
    store
        .enqueue_usage(issuer, node, DAY_SECONDS, &chunks)
        .unwrap();
    let mut recovered = Vec::new();
    let mut charged = 0u64;
    for expected in start + 1..=MAX_USAGE_SEQ {
        let NextUsageBatch::Ready(pending) = store.next_usage_batch(issuer, node).unwrap() else {
            panic!("expected stamped usage batch");
        };
        assert_eq!(
            store.next_usage_batch(issuer, node).unwrap(),
            NextUsageBatch::Ready(pending.clone())
        );
        assert_eq!(pending.seq.get(), expected);
        let mut batch = pending.batch;
        batch.id = [255; 16];
        assert!(batch.valid());
        assert!(
            serde_json::to_vec(&batch).unwrap().len() + ed25519_dalek::Signature::BYTE_SIZE
                <= MAX_REPORT_BYTES
        );
        let ReportBody::Usage { records, .. } = batch.body else {
            unreachable!()
        };
        assert!(records.len() <= USAGE_BATCH_ENTRIES);
        for record in records {
            recovered.extend(record.priority_intervals);
            charged = charged.checked_add(record.bytes).unwrap();
        }
        store
            .acknowledge_usage(issuer, pending.slot, expected)
            .unwrap();
    }
    assert_eq!(recovered, intervals);
    assert_eq!(charged, u64::MAX);
}

#[test]
fn lookup_schedule_coalesces_debounces_and_honors_cooldown() {
    use crate::node::usage::backoff::{AuthorityError, BackoffPolicy};
    let at = Instant::now();
    let ms = |v| at + Duration::from_millis(v);
    let no_jitter = BackoffPolicy {
        jitter_enabled: false,
        ..BackoffPolicy::FAST_RETRY
    };
    let mut schedule = LookupSchedule::new(at, no_jitter);

    assert_eq!(
        schedule.poll(at, ms(60_000), false, false),
        LookupAction::Wait
    );
    assert_eq!(schedule.due(), None);

    assert_eq!(
        schedule.poll(at, ms(60_000), false, true),
        LookupAction::Wait
    );
    assert_eq!(schedule.due(), Some(ms(150)));
    assert_eq!(
        schedule.poll(ms(100), ms(60_000), false, true),
        LookupAction::Wait
    );
    assert_eq!(schedule.due(), Some(ms(150)));
    assert_eq!(
        schedule.poll(ms(149), ms(60_000), false, true),
        LookupAction::Wait
    );
    assert_eq!(
        schedule.poll(ms(150), ms(60_000), false, true),
        LookupAction::Send
    );
    assert_eq!(schedule.due(), None);

    schedule.finish(ms(150), &Ok(()));
    assert_eq!(
        schedule.poll(ms(151), ms(60_000), false, true),
        LookupAction::Wait
    );
    assert_eq!(schedule.due(), Some(ms(6150)));
    assert_eq!(
        schedule.poll(ms(6000), ms(60_000), false, true),
        LookupAction::Wait
    );
    assert_eq!(
        schedule.poll(ms(6150), ms(60_000), false, true),
        LookupAction::Send
    );

    let limited = AuthorityError::from_status(
        reqwest::StatusCode::TOO_MANY_REQUESTS,
        Some(Duration::from_secs(40)),
        "/usage",
    );
    schedule.finish(ms(6150), &Err(limited));
    assert_eq!(
        schedule.poll(ms(6151), ms(60_000), false, true),
        LookupAction::Wait
    );
    assert_eq!(schedule.due(), Some(ms(46_150)));
    assert_eq!(
        schedule.poll(ms(46_149), ms(60_000), false, true),
        LookupAction::Wait
    );
}

#[test]
fn lookup_schedule_clears_and_rearms_across_status_lead_backoff_and_disablement() {
    use crate::node::usage::backoff::BackoffPolicy;
    let at = Instant::now();
    let ms = |v| at + Duration::from_millis(v);
    let mut schedule = LookupSchedule::new(at, BackoffPolicy::FAST_RETRY);

    assert_eq!(
        schedule.poll(ms(54_900), ms(60_000), false, true),
        LookupAction::Wait
    );
    assert_eq!(schedule.due(), None);

    assert_eq!(
        schedule.poll(ms(60_000), ms(120_000), true, true),
        LookupAction::Wait
    );
    assert_eq!(schedule.due(), None);
    assert_eq!(
        schedule.poll(ms(61_000), ms(120_000), false, true),
        LookupAction::Wait
    );
    assert_eq!(schedule.due(), Some(ms(61_150)));
    assert_eq!(
        schedule.poll(ms(61_150), ms(120_000), false, true),
        LookupAction::Send
    );

    schedule.status(true, ms(62_000));
    assert_eq!(
        schedule.poll(ms(62_000), ms(120_000), false, true),
        LookupAction::Wait
    );
    assert_eq!(schedule.due(), None);
    schedule.status(false, ms(68_000));
    assert_eq!(
        schedule.poll(ms(68_000), ms(120_000), false, true),
        LookupAction::Wait
    );
    assert_eq!(schedule.due(), Some(ms(68_150)));
    assert_eq!(
        schedule.poll(ms(68_050), ms(120_000), false, false),
        LookupAction::Wait
    );
    assert_eq!(schedule.due(), None);
}

#[test]
fn lookup_reenrollment_resets_retirement_backoff_without_defeating_healthy_backoff() {
    use crate::node::usage::backoff::{AuthorityError, BackoffPolicy};
    let at = Instant::now();
    let ms = |v| at + Duration::from_millis(v);
    let no_jitter = BackoffPolicy {
        jitter_enabled: false,
        ..BackoffPolicy::FAST_RETRY
    };
    let mut schedule = LookupSchedule::new(at, no_jitter);

    // Routine healthy status heartbeats (false -> false) must preserve endpoint backoff.
    let limited = AuthorityError::from_status(
        reqwest::StatusCode::TOO_MANY_REQUESTS,
        Some(Duration::from_secs(40)),
        "/usage",
    );
    schedule.finish(ms(1_000), &Err(limited));
    schedule.status(false, ms(5_000));
    assert_eq!(
        schedule.poll(ms(5_000), ms(120_000), false, true),
        LookupAction::Wait
    );
    assert_eq!(schedule.due(), Some(ms(41_000)));

    // Unauthorized retirement sets disabled=true with escalated backoff (attempt 2 -> 120s).
    assert_eq!(
        schedule.poll(ms(41_000), ms(120_000), false, true),
        LookupAction::Send
    );
    let forbidden = AuthorityError::from_status(reqwest::StatusCode::FORBIDDEN, None, "/usage");
    schedule.finish(ms(41_000), &Err(forbidden));
    assert!(schedule.is_disabled());

    // Re-enrollment (true -> false) clears both the retirement allowed_at and backoff attempts.
    schedule.status(false, ms(50_000));
    assert!(!schedule.is_disabled());
    assert_eq!(
        schedule.poll(ms(50_000), ms(120_000), false, true),
        LookupAction::Wait
    );
    assert_eq!(schedule.due(), Some(ms(50_150)));
    assert_eq!(
        schedule.poll(ms(50_150), ms(120_000), false, true),
        LookupAction::Send
    );

    // A subsequent transient error starts fresh at attempt 1 (10s), not attempt 3 (40s).
    let transient =
        AuthorityError::from_status(reqwest::StatusCode::INTERNAL_SERVER_ERROR, None, "/usage");
    schedule.finish(ms(50_150), &Err(transient));
    assert_eq!(
        schedule.poll(ms(50_200), ms(120_000), false, true),
        LookupAction::Wait
    );
    assert_eq!(schedule.due(), Some(ms(60_150)));
}

#[tokio::test]
async fn stale_admission_wakes_the_sleeping_reporter_without_a_status_write() {
    use windshare_relay_core::identifiers::ShareId;
    let now = crate::node::now().unsigned_abs();
    let state = Arc::new(Mutex::new(FakeAuthority::new(now, 1024, false)));
    let (url, server) = spawn_fake_authority(Arc::clone(&state)).await;
    let dir = tempfile::tempdir().unwrap();
    let (reporter, store, attribution) =
        cycle_reporter(dir.path(), &state.lock().unwrap(), url, None);
    let reporter = Arc::new(reporter);
    let signals = crate::node::usage::sync::SyncSignals::default();
    let mut changes = signals.blocks.subscribe();
    let task = tokio::spawn({
        let reporter = reporter.clone();
        async move { reporter.run_reports(&signals).await }
    });
    tokio::time::timeout(Duration::from_secs(3), changes.changed())
        .await
        .unwrap()
        .unwrap();
    let issuer = reporter.authority.issuer().unwrap();
    let before = store.initialize_control(now).unwrap().authorities;
    store.sync_usage_cursor(issuer, 42).unwrap();
    let resident = reporter
        .node
        .access
        .reserve(
            ShareId::new([7; 12]).unwrap(),
            attribution,
            crate::test_support::LOCAL_SOURCE,
        )
        .unwrap();
    assert_eq!(
        reporter.node.access.class(attribution, now).1,
        Some(Allowance::Stale)
    );
    let mut refreshed = reporter.node.access.changes();
    reporter.node.usage.request_entitlement(attribution);
    reporter.node.usage.request_entitlement(attribution);
    tokio::time::timeout(Duration::from_secs(3), refreshed.changed())
        .await
        .unwrap()
        .unwrap();
    assert_eq!(
        reporter.node.access.class(attribution, now).1,
        Some(Allowance::Available)
    );
    assert_eq!(state.lock().unwrap().order, ["status", "lookup"]);
    let restored = store.initialize_control(now).unwrap();
    assert_eq!(restored.authorities, before);
    assert_eq!(restored.quotas.len(), 1);
    let node = reporter.signing_key.verifying_key().to_bytes();
    let record = UsageRecord {
        account: [9; 16],
        day: now / DAY_SECONDS,
        bytes: 1,
        priority_intervals: Vec::new(),
    };
    store
        .enqueue_usage(issuer, node, now, &[vec![record]])
        .unwrap();
    let NextUsageBatch::Ready(pending) = store.next_usage_batch(issuer, node).unwrap() else {
        panic!("expected stamped usage batch");
    };
    assert_eq!(pending.seq.get(), 43);
    drop(resident);
    task.abort();
    server.abort();
}

fn no_jitter_schedule(start: Instant) -> reporting::ReportSchedule {
    use crate::node::usage::backoff::BackoffPolicy;
    reporting::ReportSchedule::with_policies(
        start,
        BackoffPolicy {
            jitter_enabled: false,
            ..BackoffPolicy::FAST_RETRY
        },
        BackoffPolicy {
            jitter_enabled: false,
            ..BackoffPolicy::STATUS_HEARTBEAT
        },
    )
}

const fn account_attribution(issuer: [u8; 32], id: u8) -> Attribution {
    Attribution::Account {
        issuer,
        account: [id; 16],
        credential: [id; 16],
    }
}

#[tokio::test]
async fn usage_backoff_suppression_rearms_pending_and_subsequent_stale_lookups() {
    let now = crate::node::now().unsigned_abs();
    let state = Arc::new(Mutex::new(FakeAuthority::new(
        now,
        2 * MICRO_USAGE_FLUSH_BYTES,
        true,
    )));
    let (url, server) = spawn_fake_authority(Arc::clone(&state)).await;
    let dir = tempfile::tempdir().unwrap();
    let (reporter, store, usage_account) =
        cycle_reporter(dir.path(), &state.lock().unwrap(), url, None);
    let issuer = reporter.authority.issuer().unwrap();
    store.sync_usage_cursor(issuer, 0).unwrap();
    reporter.node.usage.record(
        usage_account,
        usize::try_from(MICRO_USAGE_FLUSH_BYTES).unwrap(),
        now,
    );

    let signals = crate::node::usage::sync::SyncSignals::default();
    let t0 = Instant::now();
    let ms = |v| t0 + Duration::from_millis(v);
    let mut schedule = no_jitter_schedule(t0);

    reporter
        .step_reports(&mut schedule, &signals, &FixedClock::new(t0, now))
        .await;
    assert_eq!(state.lock().unwrap().order, ["usage", "status"]);
    assert_eq!(schedule.next_usage(), Some(ms(10_000)));
    assert_eq!(schedule.next_status(), ms(60_000));

    let account_a = account_attribution(issuer, 11);
    let account_b = account_attribution(issuer, 12);
    let account_c = account_attribution(issuer, 13);
    reporter.node.usage.request_entitlement(account_a);
    reporter.node.usage.lookups.wake.notified().await;
    reporter
        .step_reports(
            &mut schedule,
            &signals,
            &FixedClock::new(ms(2_000), now + 2),
        )
        .await;
    assert_eq!(schedule.next_lookup(), None);
    reporter.node.usage.request_entitlement(account_b);
    reporter
        .step_reports(
            &mut schedule,
            &signals,
            &FixedClock::new(ms(3_000), now + 3),
        )
        .await;
    assert_eq!(schedule.next_lookup(), None);
    assert!(reporter.node.usage.lookups.has_pending());

    state.lock().unwrap().fail_usage = false;
    reporter
        .step_reports(
            &mut schedule,
            &signals,
            &FixedClock::new(ms(10_000), now + 10),
        )
        .await;
    assert_eq!(schedule.next_lookup(), Some(ms(10_150)));
    reporter
        .step_reports(
            &mut schedule,
            &signals,
            &FixedClock::new(ms(10_150), now + 10),
        )
        .await;
    assert_eq!(schedule.next_lookup(), None);
    assert!(!reporter.node.usage.lookups.has_pending());
    assert_eq!(
        reporter.node.access.class(account_a, now + 10).1,
        Some(Allowance::Available)
    );
    assert_eq!(
        reporter.node.access.class(account_b, now + 10).1,
        Some(Allowance::Available)
    );

    reporter.node.usage.request_entitlement(account_c);
    tokio::time::timeout(
        Duration::from_millis(50),
        reporter.node.usage.lookups.wake.notified(),
    )
    .await
    .unwrap();
    reporter
        .step_reports(
            &mut schedule,
            &signals,
            &FixedClock::new(ms(17_000), now + 17),
        )
        .await;
    assert_eq!(schedule.next_lookup(), Some(ms(17_150)));
    reporter
        .step_reports(
            &mut schedule,
            &signals,
            &FixedClock::new(ms(17_150), now + 17),
        )
        .await;
    assert_eq!(
        reporter.node.access.class(account_c, now + 17).1,
        Some(Allowance::Available)
    );
    let guard = state.lock().unwrap();
    assert_eq!(
        guard.order,
        ["usage", "status", "usage", "lookup", "lookup"]
    );
    assert_eq!(
        guard.lookup_batches,
        vec![vec![[11; 16], [12; 16]], vec![[13; 16]]]
    );
    drop(guard);
    server.abort();
}

#[tokio::test]
async fn lookup_transient_failure_retries_and_unauthorized_disables_without_requeuing() {
    let now = crate::node::now().unsigned_abs();
    let state = Arc::new(Mutex::new(FakeAuthority::new(now, 1024, false)));
    let (url, server) = spawn_fake_authority(Arc::clone(&state)).await;
    let dir = tempfile::tempdir().unwrap();
    let (reporter, store, _) = cycle_reporter(dir.path(), &state.lock().unwrap(), url, None);
    let issuer = reporter.authority.issuer().unwrap();
    store.sync_usage_cursor(issuer, 0).unwrap();

    let signals = crate::node::usage::sync::SyncSignals::default();
    let t0 = Instant::now();
    let ms = |v| t0 + Duration::from_millis(v);
    let mut schedule = no_jitter_schedule(t0);
    reporter
        .step_reports(&mut schedule, &signals, &FixedClock::new(t0, now))
        .await;

    let account_a = account_attribution(issuer, 21);
    let account_b = account_attribution(issuer, 22);
    let account_c = account_attribution(issuer, 23);
    let account_d = account_attribution(issuer, 24);
    state.lock().unwrap().fail_lookup = Some(hyper::StatusCode::INTERNAL_SERVER_ERROR);
    reporter.node.usage.request_entitlement(account_a);
    reporter
        .step_reports(
            &mut schedule,
            &signals,
            &FixedClock::new(ms(2_000), now + 2),
        )
        .await;
    reporter
        .step_reports(
            &mut schedule,
            &signals,
            &FixedClock::new(ms(2_150), now + 2),
        )
        .await;
    assert!(reporter.node.usage.lookups.has_pending());
    assert_eq!(schedule.next_lookup(), Some(ms(12_150)));

    state.lock().unwrap().fail_lookup = None;
    reporter
        .step_reports(
            &mut schedule,
            &signals,
            &FixedClock::new(ms(12_150), now + 12),
        )
        .await;
    assert!(!reporter.node.usage.lookups.has_pending());
    assert_eq!(
        reporter.node.access.class(account_a, now + 12).1,
        Some(Allowance::Available)
    );

    state.lock().unwrap().fail_lookup = Some(hyper::StatusCode::FORBIDDEN);
    reporter.node.usage.request_entitlement(account_b);
    reporter
        .step_reports(
            &mut schedule,
            &signals,
            &FixedClock::new(ms(20_000), now + 20),
        )
        .await;
    reporter
        .step_reports(
            &mut schedule,
            &signals,
            &FixedClock::new(ms(20_150), now + 20),
        )
        .await;
    assert!(!reporter.node.usage.lookups.has_pending());
    assert_eq!(schedule.next_lookup(), None);

    reporter.node.usage.request_entitlement(account_c);
    reporter
        .step_reports(
            &mut schedule,
            &signals,
            &FixedClock::new(ms(30_000), now + 30),
        )
        .await;
    assert_eq!(schedule.next_lookup(), None);

    state.lock().unwrap().fail_lookup = None;
    reporter
        .step_reports(
            &mut schedule,
            &signals,
            &FixedClock::new(ms(60_000), now + 60),
        )
        .await;
    // Re-enrollment releases the request made during disablement, without
    // retrying the previously forbidden batch or waiting for its 403 backoff.
    assert_eq!(schedule.next_lookup(), Some(ms(60_150)));
    reporter
        .step_reports(
            &mut schedule,
            &signals,
            &FixedClock::new(ms(60_150), now + 60),
        )
        .await;
    assert_eq!(
        state.lock().unwrap().lookup_batches.last(),
        Some(&vec![[23; 16]])
    );

    reporter.node.usage.request_entitlement(account_d);
    reporter
        .step_reports(
            &mut schedule,
            &signals,
            &FixedClock::new(ms(65_000), now + 65),
        )
        .await;
    assert_eq!(schedule.next_lookup(), Some(ms(66_150)));
    reporter
        .step_reports(
            &mut schedule,
            &signals,
            &FixedClock::new(ms(66_150), now + 66),
        )
        .await;
    assert_eq!(
        reporter.node.access.class(account_d, now + 66).1,
        Some(Allowance::Available)
    );
    server.abort();
}

#[tokio::test]
async fn failed_status_keeps_lookup_demand_until_recovery() {
    let now = crate::node::now().unsigned_abs();
    let state = Arc::new(Mutex::new(FakeAuthority::new(now, 1024, false)));
    state.lock().unwrap().fail_status = Some(hyper::StatusCode::BAD_GATEWAY);
    let (url, server) = spawn_fake_authority(Arc::clone(&state)).await;
    let dir = tempfile::tempdir().unwrap();
    let (reporter, _, account) = cycle_reporter(dir.path(), &state.lock().unwrap(), url, None);
    let signals = sync::SyncSignals::default();
    let start = Instant::now();
    let mut schedule = no_jitter_schedule(start);
    reporter.node.usage.request_entitlement(account);
    reporter
        .step_reports(&mut schedule, &signals, &FixedClock::new(start, now))
        .await;
    assert!(reporter.node.usage.lookups.has_pending());
    assert_eq!(schedule.next_lookup(), None);
    assert!(schedule.next_deadline() > start);

    state.lock().unwrap().fail_status = None;
    let retry = schedule.next_status();
    reporter
        .step_reports(&mut schedule, &signals, &FixedClock::new(retry, now))
        .await;
    let due = schedule.next_lookup().unwrap();
    reporter
        .step_reports(&mut schedule, &signals, &FixedClock::new(due, now))
        .await;
    assert_eq!(state.lock().unwrap().order, ["status", "status", "lookup"]);
    assert_eq!(state.lock().unwrap().lookup_batches, [vec![[9; 16]]]);
    server.abort();
}

#[tokio::test]
async fn partial_status_preserves_omitted_and_concurrently_requested_accounts() {
    use windshare_relay_core::identifiers::ShareId;
    let now = crate::node::now().unsigned_abs();
    let state = Arc::new(Mutex::new(FakeAuthority::new(now, 1024, false)));
    let (url, server) = spawn_fake_authority(Arc::clone(&state)).await;
    let dir = tempfile::tempdir().unwrap();
    let (reporter, store, _) = cycle_reporter(dir.path(), &state.lock().unwrap(), url, None);
    let issuer = reporter.authority.issuer().unwrap();
    store.sync_usage_cursor(issuer, 0).unwrap();
    let _residents = [1, 2].map(|id| {
        let account = account_attribution(issuer, id);
        reporter.node.usage.request_entitlement(account);
        reporter
            .node
            .access
            .restore(ShareId::new([id; 12]).unwrap(), account)
            .unwrap()
    });
    let node = reporter.node.clone();
    state.lock().unwrap().omit_from_status = Some([2; 16]);
    state.lock().unwrap().on_request = Some(Box::new(move |kind| {
        if kind == "status" {
            node.usage
                .request_entitlement(account_attribution(issuer, 3));
        }
    }));
    let signals = sync::SyncSignals::default();
    let start = Instant::now();
    let mut schedule = no_jitter_schedule(start);
    reporter
        .step_reports(&mut schedule, &signals, &FixedClock::new(start, now))
        .await;
    let due = schedule.next_lookup().unwrap();
    reporter
        .step_reports(&mut schedule, &signals, &FixedClock::new(due, now))
        .await;
    assert_eq!(
        state.lock().unwrap().lookup_batches,
        [vec![[2; 16], [3; 16]]]
    );
    assert!(!reporter.node.usage.lookups.has_pending());
    assert_eq!(schedule.next_lookup(), None);
    server.abort();
}

#[tokio::test]
async fn beat_zero_status_refreshes_durable_restored_shares_before_actor_residency() {
    use crate::node::{
        Settings,
        access::{Policy, TrustedIssuer},
    };
    use crate::storage::Persistence;
    use crate::test_support::Fixture;
    use windshare_relay_access::entitlement::Class;

    let now = crate::node::now().unsigned_abs();
    let state = Arc::new(Mutex::new(FakeAuthority::new(now, 1024, false)));
    let (url, server) = spawn_fake_authority(Arc::clone(&state)).await;
    let fixture = Fixture::new();
    let identity = fixture.identity();
    let (issuer, certificate) = {
        let authority = state.lock().unwrap();
        (
            authority.root.verifying_key().to_bytes(),
            authority.certificate.clone(),
        )
    };
    let account = [42; 16];
    let attribution = Attribution::Account {
        issuer,
        account,
        credential: [43; 16],
    };

    let directory = tempfile::tempdir().unwrap();
    let db_path = directory.path().join("restart.sqlite");
    let previous = Database::open(&db_path, identity.relay).unwrap();
    previous
        .execute(identity.share, &fixture.publish_work(attribution))
        .unwrap()
        .unwrap();
    drop(previous);

    // Reopen and index recoverable records without calling `node.access.restore` yet,
    // reproducing Beat 0 Status firing before spawned recovery actors finish loading.
    let store = Database::open(&db_path, identity.relay).unwrap();
    assert_eq!(
        store
            .recoverable_records(crate::config::MAX_RESIDENT_SHARES)
            .unwrap()
            .len(),
        1
    );
    let settings = Settings {
        access: Policy {
            trusted_issuers: vec![TrustedIssuer {
                root: URL_SAFE_NO_PAD.encode(issuer),
                certificate,
            }],
            ..Policy::default()
        },
        ..Settings::default()
    };
    let node = Runtime::new(settings, store.clone()).unwrap();
    assert_eq!(
        node.access.class(attribution, now),
        (Class::Lowest, Some(Allowance::Stale))
    );
    let reporter = Reporter::new(
        node.clone(),
        store,
        Identity::generate().unwrap().key(),
        Authority {
            url,
            issuer: URL_SAFE_NO_PAD.encode(issuer),
        },
        None,
    )
    .unwrap();

    reporter.refresh().await.unwrap();
    assert_eq!(
        node.access.class(attribution, now),
        (Class::Priority, Some(Allowance::Available))
    );
    let last_status = state.lock().unwrap().last_status.clone().unwrap();
    assert!(last_status.valid());
    let ReportBody::Status {
        resident_accounts,
        load,
        ..
    } = last_status.body
    else {
        panic!("expected status report");
    };
    assert_eq!(resident_accounts, vec![account]);
    assert_eq!(load.resident_shares, 1);
    server.abort();
}
