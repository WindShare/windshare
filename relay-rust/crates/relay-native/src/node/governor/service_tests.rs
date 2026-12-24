use super::*;
use std::collections::BTreeMap;
use windshare_relay_access::AccountId;

const ISSUER: [u8; 32] = [7; 32];
// Start just before a UTC second boundary so even short runs straddle it.
const START_MS: u64 = 100_900;

impl Governor {
    pub(in crate::node) fn test_lane(&self, id: u8, attribution: Attribution) -> LaneLease {
        let id = self
            .state
            .lock()
            .unwrap()
            .register(
                Key([id; 12], [id; 16], 1),
                attribution,
                Class::Priority,
                Arc::default(),
                Arc::default(),
            )
            .unwrap();
        LaneLease {
            id,
            governor: self.clone(),
        }
    }

    pub(in crate::node) fn test_class(&self, attribution: Attribution, now: u64) -> Class {
        let mut state = self.state.lock().unwrap();
        state.ledger.bind(self.usage.reporting_issuer().unwrap());
        state
            .ledger
            .classify_at(
                self.access.classifier()(attribution),
                Duration::from_secs(now),
            )
            .class()
    }

    pub(in crate::node) fn test_record_service(&self, span: PrioritySpan) {
        let mut state = self.state.lock().unwrap();
        if let Some(issuer) = self.usage.reporting_issuer() {
            state.ledger.bind(issuer);
        }
        state.debit_span(span);
        drop(state);
    }
}

fn account(id: u8) -> Attribution {
    Attribution::Account {
        issuer: ISSUER,
        account: [id; 16],
        credential: [id; 16],
    }
}

fn sample(start: Instant, ms: u64) -> Sample {
    Sample {
        monotonic: start + Duration::from_millis(ms),
        utc: Duration::from_millis(START_MS + ms),
    }
}

#[test]
fn usage_diagnostics_release_the_scheduler_before_writing() {
    use crate::node::access::{AccessUpdate, Quota};
    use windshare_relay_access::{entitlement::Entitlement, trust::Generation};

    let access = Service::default();
    let usage = Collector::default();
    usage.configure(ISSUER);
    let governor = Governor::new(access.clone(), usage);
    let id = [1; 16];
    let update = AccessUpdate {
        authority: Generation {
            issuer: ISSUER,
            key: [2; 32],
            number: 1,
            not_before: 0,
            expires_at: 300,
        }
        .into(),
        quotas: vec![(
            (ISSUER, id),
            Quota::from_snapshot(
                Entitlement {
                    day: 0,
                    version: 1,
                    valid_until: 200,
                    remaining_bytes: 1024,
                    remaining_priority_seconds: 2,
                },
                100,
            ),
        )],
        quota_day_floor: 0,
    };
    let wrote = Arc::new(AtomicBool::new(false));
    let state = Arc::clone(&governor.state);
    let observed = Arc::clone(&wrote);
    let subscriber = tracing_subscriber::fmt()
        .with_max_level(tracing::Level::TRACE)
        .with_writer(move || {
            assert!(state.try_lock().is_ok(), "log writer blocked by scheduler");
            observed.store(true, Ordering::Relaxed);
            std::io::sink()
        })
        .finish();

    // Install the suite's global dispatcher first so parallel tests cannot
    // register a callsite against an absent subscriber.
    crate::test_support::capture_events(|| {
        tracing::subscriber::with_default(subscriber, || {
            access
                .apply_access_update(update, crate::node::access::SettledAccounts::default(), 100)
                .unwrap();
            assert!(wrote.swap(false, Ordering::Relaxed));
            governor.test_record_service(PrioritySpan {
                account: id,
                start_ms: 0,
                end_ms: 2_000,
            });
            governor.checkpoint_priority();
            assert!(wrote.swap(false, Ordering::Relaxed));
            // The scheduler prunes the synthetic day-zero snapshot on its first tick.
            governor.pump();
            assert!(wrote.load(Ordering::Relaxed));
        });
    });
}

#[test]
fn unrelated_wakes_cannot_change_service_for_the_same_grants() {
    let ordinary = run_refills(&[0, 5_000, 10_000]);
    let noisy = run_refills(&[0, 4_900, 5_000, 9_900, 10_000]);
    assert!(ordinary.1 >= 1_900, "ordinary_ms={}", ordinary.1);
    assert_eq!(ordinary.0, noisy.0);
    assert_eq!(ordinary.1, noisy.1);
}

fn run_refills(offsets_us: &[u64]) -> (Vec<(u64, u64)>, u64) {
    let mut state = State::new();
    let start = Instant::now();
    state.pacing.node.configure(Some(1_000_000), start);
    state.pacing.node.charge(MAX_FRAME);
    let lanes = [(1, Class::Priority), (2, Class::Standard)].map(|(id, class)| {
        let window = Arc::<WriteWindow>::default();
        let lane = state
            .register(
                Key([id; 12], [id; 16], 1),
                account(id),
                class,
                Arc::default(),
                window.clone(),
            )
            .unwrap();
        (lane, window)
    });
    let mut grants = Vec::new();
    for n in 0..200 {
        for &offset in offsets_us {
            let us = n * 10_000 + offset;
            let at = Sample {
                monotonic: start + Duration::from_micros(us),
                utc: Duration::from_micros(us),
            };
            if offset == 0 {
                for (lane, _) in &lanes {
                    state.offer(*lane, std::iter::repeat_n(5_000, 2), at.monotonic);
                }
            }
            state.grant_pending(None, at.monotonic, Some((ISSUER, at)));
            for (_, window) in &lanes {
                while let Some((id, _)) = state.take(WriterId::from(window.as_ref())) {
                    grants.push((id, us));
                }
            }
        }
    }
    state.close_contention(Sample {
        monotonic: start + Duration::from_micros(2_000_000),
        utc: Duration::from_micros(2_000_000),
    });
    let duration = state
        .pending_priority
        .iter()
        .map(|span| span.end_ms - span.start_ms)
        .sum();
    (grants, duration)
}

#[test]
fn a_full_queue_without_a_grant_never_spends_priority() {
    let mut state = State::new();
    let start = Instant::now();
    // Lanes 1 and 2 qualify on small frames, then lanes 3 and 4 queue full-size
    // frames that remain ungranted for >150 ms under saturation.
    state.pacing.node.configure(Some(200_000), start);
    state.pacing.node.charge(MAX_FRAME);
    let lanes = [
        (1, 5_000_u64, 0_u64),
        (2, 5_000, 0),
        (3, MAX_FRAME, 200),
        (4, MAX_FRAME, 200),
    ]
    .map(|(id, frame, join_ms)| {
        let window = Arc::<WriteWindow>::default();
        let lane = state
            .register(
                Key([id; 12], [id; 16], 1),
                account(id),
                Class::Priority,
                Arc::default(),
                window.clone(),
            )
            .unwrap();
        (id, frame, join_ms, lane, window)
    });
    let mut granted = std::collections::BTreeSet::new();
    for ms in (0..=400).step_by(5) {
        let at = sample(start, ms);
        for &(_, frame, join_ms, lane, _) in &lanes {
            if ms >= join_ms {
                state.offer(lane, std::iter::repeat(frame), at.monotonic);
            }
        }
        state.grant_pending(None, at.monotonic, Some((ISSUER, at)));
        for (id, _, _, _, window) in &lanes {
            while state.take(WriterId::from(window.as_ref())).is_some() {
                granted.insert([*id; 16]);
            }
        }
    }
    state.close_contention(sample(start, 400));
    assert!(
        granted.len() < lanes.len(),
        "fixture must leave accounts unserved"
    );
    let mut charged: BTreeMap<AccountId, u64> = BTreeMap::new();
    for span in state.pending_priority {
        *charged.entry(span.account).or_default() += span.end_ms - span.start_ms;
    }
    assert!(!charged.is_empty());
    assert!(charged.keys().all(|id| granted.contains(id)));
}

#[test]
fn local_exhaustion_survives_renewal_until_the_authority_reconciles_it() {
    use windshare_relay_access::entitlement::Entitlement;
    let access = Service::default();
    let refresh = |version, valid_until, now| {
        assert!(access.refresh(
            ISSUER,
            [1; 16],
            Entitlement {
                day: 0,
                version,
                valid_until,
                remaining_bytes: 100_000_000 - version,
                remaining_priority_seconds: 1
            },
            now
        ));
    };
    refresh(1, 200, 100);
    let usage = Collector::default();
    usage.configure(ISSUER);
    let governor = Governor::new(access.clone(), usage);
    let mut state = governor.state.lock().unwrap();
    let start = Instant::now();
    state.pacing.node.configure(Some(1_000_000), start);
    state.pacing.node.charge(MAX_FRAME);
    let lanes = [1, 2].map(|id| {
        let window = Arc::<WriteWindow>::default();
        let lane = state
            .register(
                Key([id; 12], [id; 16], 1),
                account(id),
                Class::Lowest,
                Arc::default(),
                window.clone(),
            )
            .unwrap();
        (lane, window)
    });
    let priority = lanes[0].0;
    // First grant arrives at ms = 5, so 1,000 ms of claimed service completes at ms = 1,005.
    for ms in (0..=1_005).step_by(5) {
        let at = sample(start, ms);
        let _ = governor.schedule_locked(&mut state, None, at, |state| {
            for (lane, _) in &lanes {
                // One frame per tick keeps the service boundary aligned with local exhaustion.
                state.offer(*lane, std::iter::repeat(5_000), at.monotonic);
            }
        });
        for (_, window) in &lanes {
            while state.take(WriterId::from(window.as_ref())).is_some() {}
        }
        assert_eq!(state.lane_class(priority), Class::Priority);
    }
    // The local transition cannot wait for a clock-second or access revision change.
    state.refresh_classes(&access, 101);
    assert_eq!(state.lane_class(priority), Class::Standard);
    assert_eq!(access.class(account(1), 101).0, Class::Priority);
    state.refresh_classes(&access, 200);
    assert_eq!(state.lane_class(priority), Class::Lowest);
    refresh(1, 400, 200);
    state.refresh_classes(&access, 200);
    assert_eq!(state.lane_class(priority), Class::Standard);
    // A different node's byte report advances the version without settling our service.
    refresh(2, 401, 200);
    state.refresh_classes(&access, 200);
    assert_eq!(state.lane_class(priority), Class::Standard);
}

#[derive(Default)]
struct Transfer {
    first: Option<u64>,
    last: u64,
    service: Vec<PrioritySpan>,
}

fn rotate<const N: usize>(
    flows: [(Class, u64); N],
    rate: u64,
    duration_ms: u64,
    step_ms: usize,
) -> [Transfer; N] {
    let mut state = State::new();
    let start = Instant::now();
    state.pacing.node.configure(Some(rate), start);
    state.pacing.node.charge(MAX_FRAME);
    let lanes: [_; N] = std::array::from_fn(|index| {
        let id = u8::try_from(index + 1).unwrap();
        let window = Arc::<WriteWindow>::default();
        let lane = state
            .register(
                Key([id; 12], [id; 16], 1),
                account(id),
                flows[index].0,
                Arc::default(),
                window.clone(),
            )
            .unwrap();
        (lane, window)
    });
    let mut transfers: [Transfer; N] = std::array::from_fn(|_| Transfer::default());
    for ms in (0..=duration_ms).step_by(step_ms) {
        let at = sample(start, ms);
        for ((lane, _), &(_, size)) in lanes.iter().zip(&flows) {
            state.offer(*lane, std::iter::repeat(size), at.monotonic);
        }
        state.grant_pending(None, at.monotonic, Some((ISSUER, at)));
        for ((_, window), transfer) in lanes.iter().zip(&mut transfers) {
            while state.take(WriterId::from(window.as_ref())).is_some() {
                transfer.first.get_or_insert(ms);
                transfer.last = ms;
            }
        }
    }
    state.close_contention(sample(start, duration_ms));
    for span in state.pending_priority {
        let index = usize::from(span.account[0] - 1);
        transfers[index].service.push(span);
    }
    transfers
}

fn assert_continuous(transfer: &Transfer, duration_ms: u64) {
    // Allow partial rounds at the edges. Even a slow rotation must span
    // at least half the fixture, otherwise it cannot exercise continuity.
    let first = transfer.first.expect("account never served");
    assert!(transfer.last - first >= duration_ms / 2);
    let spans = &transfer.service;
    let start = spans.first().expect("unmetered service").start_ms;
    let end = spans.last().unwrap().end_ms;
    assert!((START_MS..=START_MS + first).contains(&start));
    assert!((START_MS + transfer.last..=START_MS + duration_ms).contains(&end));
    for pair in spans.windows(2) {
        assert_eq!(pair[0].end_ms, pair[1].start_ms, "gap or double debit");
    }
}

#[test]
fn continuous_service_costs_the_same_across_frame_sizes() {
    const ACCOUNTS: usize = 10;
    const RATE: u64 = 12_500_000;
    const LARGE_FRAME: u64 = 62_500;
    const DURATION_MS: u64 = 2_000;
    let flows = std::array::from_fn::<_, ACCOUNTS, _>(|i| {
        (
            Class::Priority,
            if i % 2 == 0 { 12_500 } else { LARGE_FRAME },
        )
    });
    // Each edge may lose a partial round while all accounts take their first
    // or last turn. This bound depends only on the workload, not the scheduler tick.
    let round_ms = (LARGE_FRAME * ACCOUNTS as u64 * 1_000).div_ceil(RATE);
    for transfer in rotate(flows, RATE, DURATION_MS, 5) {
        assert_continuous(&transfer, DURATION_MS);
        let metered: u64 = transfer.service.iter().map(|s| s.end_ms - s.start_ms).sum();
        assert!(
            DURATION_MS - metered <= 2 * round_ms,
            "only {metered} ms metered"
        );
    }
}

#[test]
fn changing_grant_batching_does_not_punch_holes_in_service() {
    for step in [5, 20] {
        for transfer in rotate([(Class::Priority, 10_000); 3], 1_000_000, 1_200, step) {
            assert_continuous(&transfer, 1_200);
        }
    }
}

impl Governor {
    // Replay the mix that once produced more batches than a healthy relay could
    // deliver. Preserve the actual publication boundaries for the collector.
    pub(in crate::node) fn test_saturated_sample(duration_ms: u64) -> Vec<PrioritySpan> {
        const PRIORITY: usize = 128;
        const STANDARD: usize = 16;
        let mut flows = [(Class::Priority, 15_625); PRIORITY + STANDARD];
        flows[PRIORITY..].fill((Class::Standard, 15_625));
        let transfers = rotate(flows, 62_500_000, duration_ms, 5);
        for transfer in &transfers[..PRIORITY] {
            assert_continuous(transfer, duration_ms);
        }
        for transfer in &transfers[PRIORITY..] {
            assert!(transfer.first.is_some() && transfer.service.is_empty());
        }
        transfers
            .into_iter()
            .flat_map(|t| t.service)
            .map(|span| PrioritySpan {
                account: span.account,
                start_ms: span.start_ms - START_MS,
                end_ms: span.end_ms - START_MS,
            })
            .collect()
    }
}

#[test]
fn slow_rounds_still_count_while_other_accounts_take_their_turns() {
    for transfer in rotate([(Class::Priority, 65_536); 10], 524_288, 5_000, 25) {
        assert_continuous(&transfer, 5_000);
    }
    // Even a single turn can be longer than the lull between unrelated spikes,
    // while the healthy pump keeps observing saturation within MAX_STEP.
    for transfer in rotate([(Class::Priority, 65_536); 2], 32_768, 16_000, 25) {
        assert_continuous(&transfer, 16_000);
    }
}

#[path = "continuity_tests.rs"]
mod continuity_tests;
