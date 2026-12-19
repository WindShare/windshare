use super::*;
use std::collections::BTreeMap;
use windshare_relay_access::AccountId;

const ISSUER: [u8; 32] = [7; 32];

impl Governor {
    pub(in crate::node) fn test_class(&self, attribution: Attribution, now: u64) -> Class {
        let mut state = self.state.lock().unwrap();
        state.ledger.bind(self.usage.reporting_issuer().unwrap());
        state
            .ledger
            .classify(self.access.classifier()(attribution), now)
            .class()
    }

    pub(in crate::node) fn test_record_service(&self, span: PrioritySpan) {
        let mut state = self.state.lock().unwrap();
        let State {
            ledger,
            pending_priority,
            ..
        } = &mut *state;
        ledger.debit(span, pending_priority);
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
        utc: Duration::from_millis(100_900 + ms),
    }
}

#[test]
fn unrelated_wakes_cannot_change_service_for_the_same_grants() {
    let ordinary = run_refills(&[0, 5_000, 10_000]);
    let noisy = run_refills(&[0, 4_900, 5_000, 9_900, 10_000]);
    assert_eq!(ordinary.0.len(), 400);
    assert_eq!(ordinary.1, 1_000);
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
    let mut spans = Vec::new();
    for n in 0..200 {
        for &offset in offsets_us {
            let us = n * 10_000 + offset;
            let at = Sample {
                monotonic: start + Duration::from_micros(us),
                utc: Duration::from_micros(us),
            };
            if offset == 0 {
                for (lane, _) in &lanes {
                    state.offer(*lane, std::iter::once(5_000), at.monotonic);
                }
            }
            spans.extend(state.grant_pending(None, at.monotonic, Some((ISSUER, at))));
            for (_, window) in &lanes {
                while let Some((id, _)) = state.take(WriterId::from(window.as_ref())) {
                    grants.push((id, us));
                }
            }
            if offset == 5_000 {
                // The first actor has emptied its queue before the competing frame fits.
                spans.extend(state.grant_pending(None, at.monotonic, Some((ISSUER, at))));
            }
        }
    }
    let duration = spans.iter().map(|span| span.end_ms - span.start_ms).sum();
    (grants, duration)
}

#[test]
fn a_full_queue_without_a_grant_never_spends_priority() {
    let mut state = State::new();
    let start = Instant::now();
    // A full frame costs more than the qualifying interval, and only two fit.
    state.pacing.node.configure(Some(400_000), start);
    let lanes = [1, 2, 3, 4].map(|id| {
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
        (id, lane, window)
    });
    let mut granted = std::collections::BTreeSet::new();
    let mut spans = Vec::new();
    for ms in (0..=200).step_by(5) {
        let at = sample(start, ms);
        for (_, lane, _) in &lanes {
            state.offer(*lane, std::iter::repeat(MAX_FRAME), at.monotonic);
        }
        spans.extend(state.grant_pending(None, at.monotonic, Some((ISSUER, at))));
        for (id, _, window) in &lanes {
            while state.take(WriterId::from(window.as_ref())).is_some() {
                granted.insert([*id; 16]);
            }
        }
    }
    spans.extend(state.close_contention(sample(start, 200)));
    assert_eq!(granted.len(), 2);
    let mut charged: BTreeMap<AccountId, u64> = BTreeMap::new();
    for span in spans {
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
    for ms in (0..=1_000).step_by(5) {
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
    bytes: u64,
    first: Option<u64>,
    last: u64,
    service: Vec<PrioritySpan>,
}

fn rotate<const N: usize>(
    frames: [u64; N],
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
                Class::Priority,
                Arc::default(),
                window.clone(),
            )
            .unwrap();
        (lane, window)
    });
    let mut transfers: [Transfer; N] = std::array::from_fn(|_| Transfer::default());
    let mut spans = Vec::new();
    for ms in (0..=duration_ms).step_by(step_ms) {
        let at = sample(start, ms);
        for ((lane, _), size) in lanes.iter().zip(frames) {
            state.offer(*lane, std::iter::repeat(size), at.monotonic);
        }
        spans.extend(state.grant_pending(None, at.monotonic, Some((ISSUER, at))));
        for (((_, window), size), transfer) in lanes.iter().zip(frames).zip(&mut transfers) {
            while state.take(WriterId::from(window.as_ref())).is_some() {
                transfer.first.get_or_insert(ms);
                transfer.last = ms;
                transfer.bytes += size;
            }
        }
    }
    spans.extend(state.close_contention(sample(start, duration_ms)));
    for span in spans {
        let index = usize::from(span.account[0] - 1);
        span.append(&mut transfers[index].service);
    }
    transfers
}

fn assert_continuous(transfer: &Transfer, duration_ms: u64) {
    // The first and final partial rounds need not line up with the measurement window.
    let confirmed = transfer.last - transfer.first.unwrap();
    let [span] = transfer.service.as_slice() else {
        panic!(
            "one continuous transfer yielded {} disjoint intervals",
            transfer.service.len()
        );
    };
    let metered = span.end_ms - span.start_ms;
    assert!(
        (confirmed..=duration_ms).contains(&metered),
        "continuous for {confirmed} ms, metered {metered} ms"
    );
}

#[test]
fn equal_shares_keep_their_service_time_across_frame_sizes() {
    let frames = std::array::from_fn::<_, 10, _>(|i| if i % 2 == 0 { 12_500 } else { 62_500 });
    for transfer in rotate(frames, 12_500_000, 2_000, 5) {
        assert_eq!(transfer.bytes, 2_500_000);
        assert_continuous(&transfer, 2_000);
    }
}

#[test]
fn changing_grant_batching_does_not_punch_holes_in_service() {
    for step in [5, 20] {
        for transfer in rotate([10_000; 3], 1_000_000, 1_200, step) {
            assert_eq!(transfer.bytes, 400_000);
            assert_continuous(&transfer, 1_200);
        }
    }
}

#[test]
fn continuous_contention_stays_compact_across_many_accounts() {
    // Cross a publication boundary without simulating a whole billing minute.
    for transfer in rotate([15_625; 128], 62_500_000, 1_200, 5) {
        assert_continuous(&transfer, 1_200);
    }
}

#[test]
fn slow_rounds_still_count_while_other_accounts_take_their_turns() {
    for transfer in rotate([65_536; 10], 524_288, 5_000, 25) {
        assert_eq!(transfer.bytes, 4 * 65_536);
        assert_continuous(&transfer, 5_000);
    }
    // Even a single turn can be longer than the lull between unrelated spikes.
    for transfer in rotate([65_536; 2], 32_768, 16_000, 100) {
        assert_eq!(transfer.bytes, 4 * 65_536);
        assert_continuous(&transfer, 16_000);
    }
}
