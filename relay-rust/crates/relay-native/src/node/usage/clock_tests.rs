use super::*;
use crate::node::usage::{
    backoff::BackoffPolicy,
    reporting::{ReportClock, ReportSchedule},
};
use std::{
    sync::atomic::{AtomicU64, Ordering},
    time::Duration,
};
use tokio::time::Instant;
use windshare_relay_access::entitlement::{Allowance, DAY_SECONDS, Entitlement};

#[derive(Clone)]
struct AdvancingClock {
    base_instant: Instant,
    base_wall: u64,
    elapsed_ms: Arc<AtomicU64>,
}

impl AdvancingClock {
    fn new(base_instant: Instant, base_wall: u64) -> Self {
        Self {
            base_instant,
            base_wall,
            elapsed_ms: Arc::new(AtomicU64::new(0)),
        }
    }

    fn advance(&self, delta: Duration) {
        let delta_ms = u64::try_from(delta.as_millis()).expect("test duration fits u64");
        self.elapsed_ms.fetch_add(delta_ms, Ordering::SeqCst);
    }

    fn set_elapsed(&self, elapsed: Duration) {
        let elapsed_ms = u64::try_from(elapsed.as_millis()).expect("test duration fits u64");
        self.elapsed_ms.store(elapsed_ms, Ordering::SeqCst);
    }

    fn at(&self, offset: Duration) -> Instant {
        self.base_instant + offset
    }
}

impl ReportClock for AdvancingClock {
    fn instant(&self) -> Instant {
        self.base_instant + Duration::from_millis(self.elapsed_ms.load(Ordering::SeqCst))
    }

    fn wall_secs(&self) -> u64 {
        self.base_wall + self.elapsed_ms.load(Ordering::SeqCst) / 1000
    }
}

fn no_jitter_schedule(start: Instant) -> ReportSchedule {
    ReportSchedule::with_policies(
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

fn enqueue_batches(
    store: &Database,
    reporter: &Reporter,
    account: [u8; 16],
    wall_now: u64,
    count: usize,
) {
    let issuer = reporter.authority.issuer().unwrap();
    let node = reporter.signing_key.verifying_key().to_bytes();
    let chunks: Vec<_> = (0..count)
        .map(|_| {
            vec![UsageRecord {
                account,
                day: wall_now / DAY_SECONDS,
                bytes: 128,
                priority_intervals: Vec::new(),
            }]
        })
        .collect();
    store
        .enqueue_usage(issuer, node, wall_now, &chunks)
        .unwrap();
}

#[tokio::test]
async fn timeout_backoffs_and_drain_pacing_measure_from_completion() {
    let wall0 = crate::node::now().unsigned_abs();
    let mut fake = FakeAuthority::new(wall0, 4 * MICRO_USAGE_FLUSH_BYTES, true);
    fake.fail_status = Some(hyper::StatusCode::SERVICE_UNAVAILABLE);
    let state = Arc::new(Mutex::new(fake));
    let (url, server) = spawn_fake_authority(Arc::clone(&state)).await;
    let dir = tempfile::tempdir().unwrap();
    let (reporter, store, usage_account) =
        cycle_reporter(dir.path(), &state.lock().unwrap(), url, None);
    let issuer = reporter.authority.issuer().unwrap();
    store.sync_usage_cursor(issuer, 0).unwrap();
    reporter.node.usage.record(
        usage_account,
        usize::try_from(MICRO_USAGE_FLUSH_BYTES).unwrap(),
        wall0,
    );

    let t0 = Instant::now();
    let clock = AdvancingClock::new(t0, wall0);
    {
        let hook_clock = clock.clone();
        state.lock().unwrap().on_request = Some(Box::new(move |kind| {
            if matches!(kind, "usage" | "status") {
                hook_clock.advance(Duration::from_secs(8));
            }
        }));
    }

    let signals = crate::node::usage::sync::SyncSignals::default();
    let mut schedule = no_jitter_schedule(t0);

    // Usage times out at +8s (+10s backoff -> +18s) and Status times out at +16s (+60s -> +76s).
    reporter.step_reports(&mut schedule, &signals, &clock).await;
    assert_eq!(clock.instant(), clock.at(Duration::from_secs(16)));
    assert_eq!(
        schedule.next_usage(),
        Some(clock.at(Duration::from_secs(18)))
    );
    assert_eq!(schedule.next_status(), clock.at(Duration::from_secs(76)));

    // Enqueue a second batch so recovery drains with `has_more = true` after a slow 7s usage ack.
    enqueue_batches(&store, &reporter, [9; 16], wall0, 1);
    {
        let hook_clock = clock.clone();
        let mut guard = state.lock().unwrap();
        guard.fail_usage = false;
        guard.fail_status = None;
        guard.on_request = Some(Box::new(move |kind| match kind {
            "usage" => hook_clock.advance(Duration::from_secs(7)),
            "status" => hook_clock.advance(Duration::from_secs(1)),
            _ => {}
        }));
    }

    clock.set_elapsed(Duration::from_secs(18));
    reporter.step_reports(&mut schedule, &signals, &clock).await;
    // Start the healthy drain delay at the usage acknowledgement, before status completes.
    assert_eq!(clock.instant(), clock.at(Duration::from_secs(26)));
    assert_eq!(
        schedule.next_usage(),
        Some(clock.at(Duration::from_secs(30)))
    );
    assert_eq!(schedule.next_status(), clock.at(Duration::from_secs(86)));
    server.abort();
}

#[tokio::test]
async fn lookup_cooldown_and_backoff_measure_from_completion_across_slow_awaits() {
    let wall0 = crate::node::now().unsigned_abs();
    let state = Arc::new(Mutex::new(FakeAuthority::new(wall0, 4096, false)));
    let (url, server) = spawn_fake_authority(Arc::clone(&state)).await;
    let dir = tempfile::tempdir().unwrap();
    let (reporter, store, _) = cycle_reporter(dir.path(), &state.lock().unwrap(), url, None);
    let issuer = reporter.authority.issuer().unwrap();
    store.sync_usage_cursor(issuer, 0).unwrap();
    enqueue_batches(&store, &reporter, [9; 16], wall0, 2);

    let t0 = Instant::now();
    let clock = AdvancingClock::new(t0, wall0);
    let signals = crate::node::usage::sync::SyncSignals::default();
    // Align the second batch with the lookup deadline to exercise both awaits in one beat.
    let mut schedule = no_jitter_schedule(t0).with_drain_interval(Duration::from_secs(10));

    reporter.step_reports(&mut schedule, &signals, &clock).await;
    assert_eq!(
        schedule.next_usage(),
        Some(clock.at(Duration::from_secs(10)))
    );
    assert_eq!(schedule.next_status(), clock.at(Duration::from_secs(60)));

    let account_a = account_attribution(issuer, 31);
    let account_b = account_attribution(issuer, 32);
    reporter.node.usage.request_entitlement(account_a);
    clock.set_elapsed(Duration::from_millis(9_850));
    reporter.step_reports(&mut schedule, &signals, &clock).await;
    assert_eq!(
        schedule.next_lookup(),
        Some(clock.at(Duration::from_secs(10)))
    );

    // Usage (4s) + lookup (6s) finish at +20s, so the 6s cooldown must hold until +26s.
    {
        let hook_clock = clock.clone();
        state.lock().unwrap().on_request = Some(Box::new(move |kind| match kind {
            "usage" => hook_clock.advance(Duration::from_secs(4)),
            "lookup" => hook_clock.advance(Duration::from_secs(6)),
            _ => {}
        }));
    }
    clock.set_elapsed(Duration::from_secs(10));
    reporter.step_reports(&mut schedule, &signals, &clock).await;
    assert_eq!(clock.instant(), clock.at(Duration::from_secs(20)));
    assert_eq!(state.lock().unwrap().lookup_batches, vec![vec![[31; 16]]]);

    reporter.node.usage.request_entitlement(account_b);
    reporter.step_reports(&mut schedule, &signals, &clock).await;
    assert_eq!(
        schedule.next_lookup(),
        Some(clock.at(Duration::from_secs(26)))
    );
    assert_eq!(state.lock().unwrap().lookup_batches.len(), 1);

    // An 8s failing lookup at +26s completes at +34s and backs off 10s to +44s.
    {
        let hook_clock = clock.clone();
        let mut guard = state.lock().unwrap();
        guard.fail_lookup = Some(hyper::StatusCode::INTERNAL_SERVER_ERROR);
        guard.on_request = Some(Box::new(move |kind| {
            if kind == "lookup" {
                hook_clock.advance(Duration::from_secs(8));
            }
        }));
    }
    clock.set_elapsed(Duration::from_secs(26));
    reporter.step_reports(&mut schedule, &signals, &clock).await;
    assert_eq!(clock.instant(), clock.at(Duration::from_secs(34)));
    assert_eq!(
        schedule.next_lookup(),
        Some(clock.at(Duration::from_secs(44)))
    );
    assert!(reporter.node.usage.lookups.has_pending());
    server.abort();
}

#[tokio::test]
async fn inflight_expiring_account_is_not_dropped_by_stale_wall_clock() {
    let wall_now = crate::node::now().unsigned_abs();
    let wall_start = wall_now.saturating_sub(15);
    let state = Arc::new(Mutex::new(FakeAuthority::new(wall_now, 4096, false)));
    let (url, server) = spawn_fake_authority(Arc::clone(&state)).await;
    let dir = tempfile::tempdir().unwrap();
    let (reporter, store, _) = cycle_reporter(dir.path(), &state.lock().unwrap(), url, None);
    let issuer = reporter.authority.issuer().unwrap();
    store.sync_usage_cursor(issuer, 0).unwrap();
    enqueue_batches(&store, &reporter, [9; 16], wall_start, 2);

    let t0 = Instant::now();
    let clock = AdvancingClock::new(t0, wall_start);
    let signals = crate::node::usage::sync::SyncSignals::default();
    let mut schedule = no_jitter_schedule(t0).with_drain_interval(Duration::from_secs(10));
    reporter.step_reports(&mut schedule, &signals, &clock).await;

    let account_a = account_attribution(issuer, 41);
    let account_b = account_attribution(issuer, 42);
    let account_c = account_attribution(issuer, 43);
    // Account B is still fresh at step entry (wall_now - 5) but expires during usage (wall_now - 2).
    let entry_wall = wall_start + 10;
    assert!(reporter.node.access.refresh(
        issuer,
        [42; 16],
        Entitlement {
            version: 1,
            day: entry_wall / DAY_SECONDS,
            valid_until: entry_wall + 3,
            remaining_bytes: 1024,
            remaining_priority_seconds: 600,
        },
        entry_wall,
    ));

    reporter.node.usage.request_entitlement(account_a);
    reporter.node.usage.request_entitlement(account_c);
    clock.set_elapsed(Duration::from_millis(9_850));
    reporter.step_reports(&mut schedule, &signals, &clock).await;
    assert_eq!(
        schedule.next_lookup(),
        Some(clock.at(Duration::from_secs(10)))
    );

    {
        let hook_clock = clock.clone();
        let node = reporter.node.clone();
        state.lock().unwrap().on_request = Some(Box::new(move |kind| {
            if kind == "usage" {
                hook_clock.advance(Duration::from_secs(5));
                let now = hook_clock.wall_secs();
                assert_eq!(
                    node.access.allowance(issuer, [42; 16], now),
                    Allowance::Stale
                );
                node.usage.request_entitlement(account_b);
                // Meanwhile account C receives a fresh ticket snapshot while usage is in flight.
                node.access.refresh(
                    issuer,
                    [43; 16],
                    Entitlement {
                        version: 1,
                        day: now / DAY_SECONDS,
                        valid_until: now + 300,
                        remaining_bytes: 1024,
                        remaining_priority_seconds: 600,
                    },
                    now,
                );
            }
        }));
    }

    clock.set_elapsed(Duration::from_secs(10));
    reporter.step_reports(&mut schedule, &signals, &clock).await;
    assert_eq!(
        state.lock().unwrap().lookup_batches,
        vec![vec![[41; 16], [42; 16]]]
    );
    assert_eq!(
        reporter.node.access.class(account_b, clock.wall_secs()).1,
        Some(Allowance::Available)
    );
    server.abort();
}

#[tokio::test]
async fn healthy_housekeeping_and_status_stay_phase_aligned_despite_http_latency() {
    let wall0 = crate::node::now().unsigned_abs();
    let state = Arc::new(Mutex::new(FakeAuthority::new(
        wall0,
        10 * MICRO_USAGE_FLUSH_BYTES,
        false,
    )));
    let (url, server) = spawn_fake_authority(Arc::clone(&state)).await;
    let dir = tempfile::tempdir().unwrap();
    let (reporter, store, usage_account) =
        cycle_reporter(dir.path(), &state.lock().unwrap(), url, None);
    let issuer = reporter.authority.issuer().unwrap();
    store.sync_usage_cursor(issuer, 0).unwrap();

    let t0 = Instant::now();
    let clock = AdvancingClock::new(t0, wall0);
    {
        let hook_clock = clock.clone();
        state.lock().unwrap().on_request = Some(Box::new(move |kind| match kind {
            "usage" => hook_clock.advance(Duration::from_millis(200)),
            "status" => hook_clock.advance(Duration::from_millis(250)),
            _ => {}
        }));
    }

    let signals = crate::node::usage::sync::SyncSignals::default();
    let mut schedule = no_jitter_schedule(t0);

    for beat in 0..3u64 {
        let elapsed = Duration::from_secs(beat * 60);
        clock.set_elapsed(elapsed);
        reporter.node.usage.record(
            usage_account,
            usize::try_from(MICRO_USAGE_FLUSH_BYTES).unwrap(),
            clock.wall_secs(),
        );
        reporter.step_reports(&mut schedule, &signals, &clock).await;
        let expected_next = clock.at(Duration::from_secs((beat + 1) * 60));
        assert_eq!(schedule.next_housekeeping(), expected_next);
        assert_eq!(schedule.next_status(), expected_next);
    }

    assert_eq!(
        state.lock().unwrap().order,
        ["usage", "status", "usage", "status", "usage", "status"]
    );
    server.abort();
}

const REPORT_CYCLES: usize = 3;

#[tokio::test]
async fn healthy_delivery_clears_each_bursty_minute_before_the_next_flush() {
    // The previous burst workload produced eight batches per minute. Keep
    // testing this drain capacity even as continuous records get smaller.
    const BATCHES: usize = 8;
    let delivered = healthy_delivery(|reporter, store, account, at| {
        enqueue_batches(store, reporter, [9; 16], at, BATCHES - 1);
        reporter.node.usage.record(
            account,
            usize::try_from(MICRO_USAGE_FLUSH_BYTES).unwrap(),
            at,
        );
    })
    .await;
    assert_eq!(
        delivered.lock().unwrap().seen_seqs.len(),
        REPORT_CYCLES * BATCHES
    );
}

#[tokio::test]
async fn sustained_competition_reports_all_service_before_the_next_flush() {
    // Repeat a short real rotation across each reporting period. Partial
    // rounds at replay boundaries deliberately put extra pressure on batching.
    const SAMPLE_MS: u64 = 1_200;
    let sample = crate::node::governor::Governor::test_saturated_sample(SAMPLE_MS);
    let mut expected = BTreeMap::<AccountId, u64>::new();
    let delivered = healthy_delivery(|reporter, _, _, at| {
        let start = (at - REPORT_INTERVAL_SECONDS) * MILLIS_PER_SECOND;
        let end = at * MILLIS_PER_SECOND;
        let mut spans = Vec::new();
        for base in (start..end).step_by(usize::try_from(SAMPLE_MS).unwrap()) {
            for part in &sample {
                let span = PrioritySpan {
                    account: part.account,
                    start_ms: base + part.start_ms,
                    end_ms: (base + part.end_ms).min(end),
                };
                if span.start_ms < span.end_ms {
                    *expected.entry(span.account).or_default() += span.end_ms - span.start_ms;
                    spans.push(span);
                }
            }
        }
        reporter.node.usage.record_priority(&spans);
    })
    .await;
    assert_eq!(delivered.lock().unwrap().received_priority_ms, expected);
}

async fn healthy_delivery(
    mut produce: impl FnMut(&Reporter, &Database, Attribution, u64),
) -> Arc<Mutex<FakeAuthority>> {
    const ACK_LATENCY: Duration = Duration::from_secs(2);
    let wall = crate::node::now().unsigned_abs();
    let start = Instant::now();
    let clock = AdvancingClock::new(start, wall);
    let mut authority = FakeAuthority::new(wall, u64::MAX, false);
    let network = clock.clone();
    authority.on_request = Some(Box::new(move |kind| {
        if kind == "usage" {
            network.advance(ACK_LATENCY);
        }
    }));
    let state = Arc::new(Mutex::new(authority));
    let (url, server) = spawn_fake_authority(Arc::clone(&state)).await;
    let dir = tempfile::tempdir().unwrap();
    let (reporter, store, account) = cycle_reporter(dir.path(), &state.lock().unwrap(), url, None);
    let issuer = reporter.authority.issuer().unwrap();
    store.sync_usage_cursor(issuer, 0).unwrap();
    let signals = sync::SyncSignals::default();
    let mut schedule = ReportSchedule::new(start);

    for cycle in 0..REPORT_CYCLES {
        let beat = u64::try_from(cycle).unwrap() * REPORT_INTERVAL_SECONDS;
        produce(&reporter, &store, account, wall + beat);
        let boundary = clock.at(Duration::from_secs(beat + REPORT_INTERVAL_SECONDS));
        while schedule.next_deadline() < boundary {
            let due = schedule.next_deadline();
            assert!(due >= clock.instant());
            clock.set_elapsed(due - start);
            reporter.step_reports(&mut schedule, &signals, &clock).await;
            assert!(schedule.next_deadline() > due, "reporting stalled");
        }
        assert!(clock.instant() < boundary);
        assert!(!store.has_pending_usage(issuer).unwrap());
        assert_eq!(schedule.next_usage(), None);
        assert_eq!(schedule.next_deadline(), boundary);
    }
    assert_eq!(state.lock().unwrap().status_builds.len(), REPORT_CYCLES);
    server.abort();
    state
}

#[tokio::test]
async fn slow_usage_crossing_status_deadline_does_not_preempt_housekeeping_flush() {
    let wall0 = crate::node::now().unsigned_abs();
    let state = Arc::new(Mutex::new(FakeAuthority::new(
        wall0,
        10 * MICRO_USAGE_FLUSH_BYTES,
        false,
    )));
    let (url, server) = spawn_fake_authority(Arc::clone(&state)).await;
    let dir = tempfile::tempdir().unwrap();
    let (reporter, store, usage_account) =
        cycle_reporter(dir.path(), &state.lock().unwrap(), url, None);
    let issuer = reporter.authority.issuer().unwrap();
    store.sync_usage_cursor(issuer, 0).unwrap();
    enqueue_batches(&store, &reporter, [9; 16], wall0, 2);

    let t0 = Instant::now();
    let clock = AdvancingClock::new(t0, wall0);
    let signals = crate::node::usage::sync::SyncSignals::default();
    let mut schedule = no_jitter_schedule(t0).with_drain_interval(Duration::from_secs(58));

    // Beat 0 delivers batch 1 (next_usage = +58s) and aligns housekeeping/status at +60s.
    reporter.step_reports(&mut schedule, &signals, &clock).await;
    assert_eq!(
        schedule.next_usage(),
        Some(clock.at(Duration::from_secs(58)))
    );
    assert_eq!(
        schedule.next_housekeeping(),
        clock.at(Duration::from_secs(60))
    );
    assert_eq!(schedule.next_status(), clock.at(Duration::from_secs(60)));

    // Record new usage waiting for the +60s housekeeping flush, then let the +58s drain cross +60s.
    reporter.node.usage.record(
        usage_account,
        usize::try_from(MICRO_USAGE_FLUSH_BYTES).unwrap(),
        wall0 + 58,
    );
    {
        let hook_clock = clock.clone();
        state.lock().unwrap().on_request = Some(Box::new(move |kind| {
            if kind == "usage" {
                hook_clock.advance(Duration::from_secs(4));
            }
        }));
    }

    clock.set_elapsed(Duration::from_secs(58));
    reporter.step_reports(&mut schedule, &signals, &clock).await;
    assert_eq!(clock.instant(), clock.at(Duration::from_secs(62)));
    assert_eq!(state.lock().unwrap().order, ["usage", "status", "usage"]);
    assert_eq!(
        schedule.next_housekeeping(),
        clock.at(Duration::from_secs(60))
    );
    assert_eq!(schedule.next_status(), clock.at(Duration::from_secs(60)));

    // The immediate next beat at +62s flushes pending usage, delivers it, and then runs status.
    state.lock().unwrap().on_request = None;
    reporter.step_reports(&mut schedule, &signals, &clock).await;
    assert_eq!(
        state.lock().unwrap().order,
        ["usage", "status", "usage", "usage", "status"]
    );
    assert_eq!(state.lock().unwrap().acknowledged_seq, 3);
    server.abort();
}

#[tokio::test]
async fn transient_cursor_check_error_still_wakes_usage_after_status_persists_cursor() {
    let wall0 = crate::node::now().unsigned_abs();
    let mut fake = FakeAuthority::new(wall0, 10 * MICRO_USAGE_FLUSH_BYTES, false);
    fake.acknowledged_seq = 42;
    let state = Arc::new(Mutex::new(fake));
    let (url, server) = spawn_fake_authority(Arc::clone(&state)).await;
    let dir = tempfile::tempdir().unwrap();
    let (reporter, store, usage_account) =
        cycle_reporter(dir.path(), &state.lock().unwrap(), url, None);
    let issuer = reporter.authority.issuer().unwrap();
    let node = reporter.signing_key.verifying_key().to_bytes();

    reporter.node.usage.record(
        usage_account,
        usize::try_from(MICRO_USAGE_FLUSH_BYTES).unwrap(),
        wall0,
    );

    let t0 = Instant::now();
    let clock = AdvancingClock::new(t0, wall0);
    let signals = crate::node::usage::sync::SyncSignals::default();
    let mut schedule = no_jitter_schedule(t0);

    // Beat 0: cursor-bootstrap pre-check fails transiently (e.g. SQLITE_BUSY), so
    // `attempt_usage` runs first, observes `WaitingForCursor`, and `attempt_status`
    // in the same beat writes the cursor and immediately re-arms usage delivery.
    reporter
        .step_reports_with_bootstrap(&mut schedule, &signals, &clock, async || {
            Err(anyhow::anyhow!("database is locked"))
        })
        .await;
    assert_eq!(state.lock().unwrap().order, ["status"]);
    assert_eq!(schedule.usage_attempts(), 0);
    assert!(!schedule.is_waiting_for_cursor());
    assert_eq!(schedule.next_usage(), Some(clock.instant()));

    // Immediate next beat delivers the queued batch stamped at seq = 43.
    reporter.step_reports(&mut schedule, &signals, &clock).await;
    {
        let guard = state.lock().unwrap();
        assert_eq!(guard.order, ["status", "usage"]);
        assert_eq!(guard.seen_seqs, [43]);
        assert_eq!(guard.acknowledged_seq, 43);
    }
    assert_eq!(schedule.next_usage(), None);
    assert!(!schedule.is_waiting_for_cursor());
    assert_eq!(
        store.next_usage_batch(issuer, node).unwrap(),
        NextUsageBatch::Empty
    );
    server.abort();
}

#[tokio::test]
async fn usage_flushed_while_status_backed_off_waits_for_cursor_without_dropping_wake() {
    let wall0 = crate::node::now().unsigned_abs();
    let mut fake = FakeAuthority::new(wall0, 10 * MICRO_USAGE_FLUSH_BYTES, false);
    fake.acknowledged_seq = 7;
    fake.fail_status = Some(hyper::StatusCode::SERVICE_UNAVAILABLE);
    let state = Arc::new(Mutex::new(fake));
    let (url, server) = spawn_fake_authority(Arc::clone(&state)).await;
    let dir = tempfile::tempdir().unwrap();
    let (reporter, store, usage_account) =
        cycle_reporter(dir.path(), &state.lock().unwrap(), url, None);
    let issuer = reporter.authority.issuer().unwrap();
    let node = reporter.signing_key.verifying_key().to_bytes();

    let t0 = Instant::now();
    let clock = AdvancingClock::new(t0, wall0);
    let signals = crate::node::usage::sync::SyncSignals::default();
    let mut schedule = no_jitter_schedule(t0);

    // Beat 0 (+0s) with an empty outbox stays Idle (not WaitingForCursor); status fails -> +60s.
    reporter.step_reports(&mut schedule, &signals, &clock).await;
    assert_eq!(schedule.next_usage(), None);
    assert!(!schedule.is_waiting_for_cursor());
    assert_eq!(schedule.next_status(), clock.at(Duration::from_secs(60)));

    // Beat 1 (+60s) still fails status -> exponential backoff pushes next_status to +180s
    // while housekeeping continues at +120s.
    clock.set_elapsed(Duration::from_secs(60));
    reporter.step_reports(&mut schedule, &signals, &clock).await;
    assert_eq!(
        schedule.next_housekeeping(),
        clock.at(Duration::from_secs(120))
    );
    assert_eq!(schedule.next_status(), clock.at(Duration::from_secs(180)));

    // Beat 2 (+120s): usage flushes while status_due is false; attempt_usage hits
    // WaitingForCursor without backing off or dropping the cursor wait.
    clock.set_elapsed(Duration::from_secs(120));
    reporter.node.usage.record(
        usage_account,
        usize::try_from(MICRO_USAGE_FLUSH_BYTES).unwrap(),
        clock.wall_secs(),
    );
    reporter.step_reports(&mut schedule, &signals, &clock).await;
    assert!(schedule.is_waiting_for_cursor());
    assert_eq!(schedule.next_usage(), None);
    assert_eq!(schedule.usage_attempts(), 0);
    assert_eq!(state.lock().unwrap().order, ["status", "status"]);

    // Beat 3 (+180s): authority recovers. Even if the cursor-bootstrap pre-check hits a
    // transient error (and attempt_usage does not run), WaitingForCursor ensures Status
    // wakes usage delivery as soon as it persists the cursor.
    state.lock().unwrap().fail_status = None;
    clock.set_elapsed(Duration::from_secs(180));
    reporter
        .step_reports_with_bootstrap(&mut schedule, &signals, &clock, async || {
            Err(anyhow::anyhow!("database is locked"))
        })
        .await;
    assert!(!schedule.is_waiting_for_cursor());
    assert_eq!(
        schedule.next_usage(),
        Some(clock.at(Duration::from_secs(180)))
    );

    // Immediate next beat delivers the pending batch at seq = 8.
    reporter.step_reports(&mut schedule, &signals, &clock).await;
    {
        let guard = state.lock().unwrap();
        assert_eq!(guard.order, ["status", "status", "status", "usage"]);
        assert_eq!(guard.seen_seqs, [8]);
        assert_eq!(guard.acknowledged_seq, 8);
    }
    assert_eq!(schedule.next_usage(), None);
    assert_eq!(
        store.next_usage_batch(issuer, node).unwrap(),
        NextUsageBatch::Empty
    );
    server.abort();
}

#[tokio::test]
async fn lost_reply_duplicate_at_acknowledged_seq_completes_without_quarantine() {
    use sha2::{Digest, Sha256};
    use windshare_relay_access::{trust, usage::USAGE_DOMAIN};

    let wall0 = crate::node::now().unsigned_abs();
    let mut fake = FakeAuthority::new(wall0, 10 * MICRO_USAGE_FLUSH_BYTES, false);
    fake.acknowledged_seq = 6;
    let state = Arc::new(Mutex::new(fake));
    let (url, server) = spawn_fake_authority(Arc::clone(&state)).await;
    let dir = tempfile::tempdir().unwrap();
    let (reporter, store, _) = cycle_reporter(dir.path(), &state.lock().unwrap(), url, None);
    let issuer = reporter.authority.issuer().unwrap();
    let node = reporter.signing_key.verifying_key().to_bytes();

    // Stamp batch seq=6 locally, then simulate authority having already applied that exact signed
    // payload before its HTTP 200 reply was lost and Status advanced the local cursor to 6.
    store.sync_usage_cursor(issuer, 5).unwrap();
    enqueue_batches(&store, &reporter, [9; 16], wall0, 1);
    let NextUsageBatch::Ready(stamped) = store.next_usage_batch(issuer, node).unwrap() else {
        panic!("expected stamped seq=6 batch");
    };
    let signed = trust::sign(
        USAGE_DOMAIN,
        &serde_json::to_vec(&stamped.batch).unwrap(),
        &reporter.signing_key,
    );
    state.lock().unwrap().last_digest = Some(Sha256::digest(&signed).into());
    store.sync_usage_cursor(issuer, 6).unwrap();

    let t0 = Instant::now();
    let clock = AdvancingClock::new(t0, wall0);
    let signals = crate::node::usage::sync::SyncSignals::default();
    let mut schedule = no_jitter_schedule(t0);

    reporter.step_reports(&mut schedule, &signals, &clock).await;
    assert_eq!(schedule.next_usage(), None);
    assert_eq!(
        store.next_usage_batch(issuer, node).unwrap(),
        NextUsageBatch::Empty
    );

    let sql = rusqlite::Connection::open(dir.path().join("cycle.db")).unwrap();
    let quarantined: i64 = sql
        .query_row("SELECT COUNT(*) FROM usage_outbox_quarantine", [], |row| {
            row.get(0)
        })
        .unwrap();
    assert_eq!(quarantined, 0);
    server.abort();
}
