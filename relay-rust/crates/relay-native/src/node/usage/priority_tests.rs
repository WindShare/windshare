use super::*;
use crate::node::usage::lookup::LookupSchedule;
use std::time::Duration;
use tokio::time::Instant;
use windshare_relay_access::{
    entitlement::{Allowance, DAY_SECONDS},
    usage::{DayInterval, MAX_REPORT_BYTES, MAX_USAGE_SEQ, USAGE_BATCH_ENTRIES},
};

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
    collector.record_priority(&[
        (account, midnight - 1),
        (account, midnight),
        (account, midnight + 1),
    ]);
    let drained = collector.drain_due(midnight).ready;
    assert_eq!(drained.len(), 2);
    collector.record_priority(&[(account, midnight + 2), (account, midnight + 1)]);
    collector.restore(drained);
    reporter
        .flush(FlushMode::Due, midnight - 30, || {
            i64::try_from(midnight - 30).unwrap()
        })
        .await
        .unwrap();
    store.sync_usage_cursor(issuer, 0).unwrap();
    let node = reporter.signing_key.verifying_key().to_bytes();
    let batch = store.next_usage_batch(issuer, node).unwrap().unwrap().batch;
    assert!(batch.valid());
    assert_eq!(batch.created_at, midnight + 3);
    let ReportBody::Usage { records, .. } = batch.body else {
        unreachable!()
    };
    assert_eq!(records[0].priority_intervals, [DayInterval(86399, 86400)]);
    assert_eq!(records[1].priority_intervals, [DayInterval(0, 3)]);
    assert!(records.iter().all(|r| r.bytes == 0));
}

#[test]
fn oversized_account_days_fit_after_worst_case_outbox_stamping() {
    let directory = tempfile::tempdir().unwrap();
    let store = usage_store(&directory.path().join("usage.db"));
    let issuer = [254; 32];
    let node = [255; 32];
    let intervals: Vec<_> = (0..43_200).map(|i| DayInterval(2 * i, 2 * i + 1)).collect();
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
        let pending = store.next_usage_batch(issuer, node).unwrap().unwrap();
        assert_eq!(
            store.next_usage_batch(issuer, node).unwrap().as_ref(),
            Some(&pending)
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
fn lookup_schedule_coalesces_debounces_and_honors_node_backoff() {
    use crate::node::usage::backoff::AuthorityError;
    let at = Instant::now();
    let ms = |v| at + Duration::from_millis(v);
    let mut schedule = LookupSchedule::new(at);
    schedule.wake(at);
    schedule.wake(ms(100));
    assert!(!schedule.may_send(ms(149), ms(60_000), false));
    assert!(schedule.may_send(ms(150), ms(60_000), false));
    schedule.finish(ms(150), &Ok(()));
    schedule.wake(ms(151));
    assert!(!schedule.may_send(ms(6000), ms(60_000), false));
    assert!(schedule.may_send(ms(6150), ms(60_000), false));
    let limited = AuthorityError::from_status(
        reqwest::StatusCode::TOO_MANY_REQUESTS,
        Some(Duration::from_secs(40)),
        "/usage",
    );
    schedule.finish(ms(6150), &Err(limited));
    schedule.wake(ms(6151));
    assert!(!schedule.may_send(ms(46_149), ms(60_000), false));
    assert!(!schedule.may_send(ms(59_000), ms(60_000), false));
    schedule.wake(ms(60_000));
    assert!(!schedule.may_send(ms(61_000), ms(120_000), true));
    schedule.status(true);
    schedule.wake(ms(62_000));
    assert!(!schedule.may_send(ms(63_000), ms(120_000), false));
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
    let (signals, mut changes) = tokio::sync::watch::channel(backoff::StatusSignal::default());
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
        .reserve(ShareId::new([7; 12]).unwrap(), attribution)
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
    assert_eq!(
        store
            .next_usage_batch(issuer, node)
            .unwrap()
            .unwrap()
            .seq
            .get(),
        43
    );
    drop(resident);
    task.abort();
    server.abort();
}
