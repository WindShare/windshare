use super::{
    contention::{Candidates, Episodes, Pressure, Sample},
    *,
};
use windshare_relay_access::{
    AccountId, Issuer,
    entitlement::{DAY_SECONDS, Entitlement},
};

const ISSUER: Issuer = [7; 32];
const FRAME: u64 = 16 * 1024;

fn account(id: u8) -> Attribution {
    Attribution::Account {
        issuer: ISSUER,
        account: [id; 16],
        credential: [id; 16],
    }
}

fn served(
    rate: Option<u64>,
    peers: [Attribution; 2],
    stalled: Option<usize>,
    priority_spent: bool,
) -> Vec<(AccountId, u64)> {
    let access = Service::default();
    let mut state = State::new();
    let start = Instant::now();
    state.pacing.node.configure(rate, start);
    for id in [1, 2] {
        access.refresh(
            ISSUER,
            [id; 16],
            Entitlement {
                day: 0,
                version: 1,
                valid_until: 300,
                remaining_bytes: 100,
                remaining_priority_seconds: if priority_spent && id == 2 { 0 } else { 600 },
            },
            100,
        );
    }
    state.refresh_classes(&access, 100);
    let windows = [Arc::<WriteWindow>::default(), Arc::default()];
    let _blocked: Vec<_> = stalled
        .into_iter()
        .flat_map(|i| {
            (0..crate::config::SUBMITTED_DATA_FRAMES)
                .map(|_| windows[i].reserve(1).unwrap())
                .collect::<Vec<_>>()
        })
        .collect();
    let lanes = [0, 1].map(|i| {
        state
            .register(
                Key([u8::try_from(i + 1).unwrap(); 12], [1; 16], 1),
                peers[i],
                access.class(peers[i], 100).0,
                Arc::default(),
                Arc::clone(&windows[i]),
            )
            .unwrap()
    });
    let mut emitted = Vec::new();
    for ms in 0..400 {
        let offset = Duration::from_millis(ms);
        let now = start + offset;
        let at = Sample {
            monotonic: now,
            utc: Duration::from_secs(100) + offset,
        };
        for (i, lane) in lanes.into_iter().enumerate() {
            state.offer(lane, std::iter::repeat(FRAME), now);
            emitted.extend(state.grant_pending(None, now, Some((ISSUER, at))));
            while let Some((_, permit)) = state.take(WriterId::from(windows[i].as_ref())) {
                drop(permit);
            }
        }
    }
    emitted.sort_unstable();
    emitted
}

#[test]
fn only_distinct_writable_principals_on_saturated_nodes_spend_time() {
    for rate in [625_000, 1_250_000, 12_500_000, 37_500_000] {
        assert_eq!(
            served(Some(rate), [account(1), account(2)], None, false),
            [([1; 16], 100), ([2; 16], 100)],
            "rate {rate}"
        );
        assert_eq!(
            served(Some(rate), [account(1), account(2)], None, true),
            [([1; 16], 100)]
        );
        assert_eq!(
            served(
                Some(rate),
                [account(1), Attribution::Anonymous],
                None,
                false
            ),
            [([1; 16], 100)]
        );
        assert_eq!(
            served(Some(rate), [account(1), account(1)], None, false),
            []
        );
        for stalled in [0, 1] {
            assert_eq!(
                served(
                    Some(rate),
                    [account(1), Attribution::Anonymous],
                    Some(stalled),
                    false
                ),
                []
            );
        }
    }
    assert_eq!(
        served(Some(1_000_000_000), [account(1), account(2)], None, false),
        []
    );
    assert_eq!(served(None, [account(1), account(2)], None, false), []);
}

#[test]
fn episodes_emit_before_sleep_split_midnight_and_clamp_process_pauses() {
    let start = Instant::now();
    let mut tracker = Episodes::default();
    let mut peers = Candidates::default();
    peers.add(account(1).principal([0; 12]), Class::Priority, ISSUER);
    peers.add(Principal::Local([3; 16]), Class::Standard, ISSUER);
    let mut sample = |ms, pressure| {
        tracker.observe(
            Sample {
                monotonic: start + Duration::from_millis(ms),
                utc: Duration::from_millis(DAY_SECONDS * 1000 - 150 + ms),
            },
            pressure,
            peers.accounts(),
        )
    };
    let mut emitted = Vec::new();
    for ms in 0..=300 {
        let pressure = if ms % 5 == 0 {
            Pressure::Saturated
        } else {
            Pressure::Handoff
        };
        emitted.extend(sample(ms, pressure));
    }
    assert_eq!(
        emitted,
        [([1; 16], DAY_SECONDS - 1), ([1; 16], DAY_SECONDS)]
    );
    assert_eq!(sample(301, Pressure::Idle), []);
    assert_eq!(sample(1200, Pressure::Saturated), []);
    assert_eq!(sample(40_000, Pressure::Idle), []);
}

#[test]
fn a_new_account_cannot_start_an_episode_during_another_accounts_handoff() {
    let start = Instant::now();
    let mut tracker = Episodes::default();
    let mut emitted = Vec::new();
    for ms in 0..=250 {
        let at = Sample {
            monotonic: start + Duration::from_millis(ms),
            utc: Duration::from_millis(100_000 + ms),
        };
        if ms % 5 == 0 {
            emitted.extend(tracker.observe(at, Pressure::Saturated, &[[1; 16]]));
        } else {
            emitted.extend(tracker.observe(at, Pressure::Handoff, &[[1; 16], [2; 16]]));
        }
    }
    assert_eq!(emitted, [([1; 16], 100)]);
}

#[test]
fn just_granted_priority_and_bandwidth_limited_writer_handoffs_both_meter() {
    // One-head offers leave only the competing head after a grant. With lookahead,
    // the same priority writer's successor is selected during the socket handoff.
    for (rate, step_ms, lookahead) in [(1_000_000, 10, 1), (12_500_000, 4, 3), (37_500_000, 1, 3)] {
        one_grant_per_refill(rate, step_ms, lookahead);
    }
}

fn one_grant_per_refill(rate: u64, step_ms: usize, lookahead: usize) {
    let access = Service::default();
    let mut state = State::new();
    let start = Instant::now();
    state.pacing.node.configure(Some(rate), start);
    access.refresh(
        ISSUER,
        [1; 16],
        Entitlement {
            version: 1,
            day: 0,
            valid_until: 300,
            remaining_bytes: 1,
            remaining_priority_seconds: 1,
        },
        100,
    );
    state.refresh_classes(&access, 100);
    let windows = [Arc::<WriteWindow>::default(), Arc::default()];
    let _occupied = windows.each_ref().map(|w| w.reserve(1).unwrap());
    let frame = rate * u64::try_from(step_ms).unwrap() / 1000;
    let lanes = [account(1), Attribution::Anonymous]
        .into_iter()
        .enumerate()
        .map(|(i, peer)| {
            state
                .register(
                    Key([u8::try_from(i + 1).unwrap(); 12], [0; 16], 1),
                    peer,
                    access.class(peer, 100).0,
                    Arc::default(),
                    Arc::clone(&windows[i]),
                )
                .unwrap()
        })
        .collect::<Vec<_>>();
    let mut emitted = Vec::new();
    // Exactly one frame fits at each refill. Both actors republish before the next pass.
    state.pacing.node.charge(MAX_FRAME);
    for ms in (0..=200).step_by(step_ms) {
        let now = start + Duration::from_millis(ms);
        for lane in &lanes {
            state.offer(*lane, std::iter::repeat_n(frame, lookahead), now);
        }
        emitted.extend(state.grant_pending(
            None,
            now,
            Some((
                ISSUER,
                Sample {
                    monotonic: now,
                    utc: Duration::from_millis(100_000 + ms),
                },
            )),
        ));
        for window in &windows {
            drop(state.take(WriterId::from(window.as_ref())));
        }
    }
    assert_eq!(emitted, [([1; 16], 100)]);
}
