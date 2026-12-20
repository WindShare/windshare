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

fn span(id: u8, start_ms: u64, end_ms: u64) -> PrioritySpan {
    PrioritySpan {
        account: [id; 16],
        start_ms,
        end_ms,
    }
}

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
) -> Vec<AccountId> {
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
    for ms in 0..400 {
        let offset = Duration::from_millis(ms);
        let now = start + offset;
        let at = Sample {
            monotonic: now,
            utc: Duration::from_secs(100) + offset,
        };
        for (i, lane) in lanes.into_iter().enumerate() {
            state.offer(lane, std::iter::repeat(FRAME), now);
            state.grant_pending(None, now, Some((ISSUER, at)));
            while let Some((_, permit)) = state.take(WriterId::from(windows[i].as_ref())) {
                drop(permit);
            }
        }
    }
    let mut accounts: Vec<_> = state
        .pending_priority
        .into_iter()
        .map(|span| span.account)
        .collect();
    accounts.sort_unstable();
    accounts.dedup();
    accounts
}

#[test]
fn only_distinct_writable_principals_on_saturated_nodes_spend_time() {
    const NONE: &[AccountId] = &[];
    for rate in [625_000, 1_250_000, 12_500_000, 37_500_000] {
        assert_eq!(
            served(Some(rate), [account(1), account(2)], None, false),
            [[1; 16], [2; 16]],
            "rate {rate}"
        );
        assert_eq!(
            served(Some(rate), [account(1), account(2)], None, true),
            [[1; 16]]
        );
        assert_eq!(
            served(
                Some(rate),
                [account(1), Attribution::Anonymous],
                None,
                false
            ),
            [[1; 16]]
        );
        assert_eq!(
            served(Some(rate), [account(1), account(1)], None, false),
            NONE
        );
        for stalled in [0, 1] {
            assert_eq!(
                served(
                    Some(rate),
                    [account(1), Attribution::Anonymous],
                    Some(stalled),
                    false
                ),
                NONE
            );
        }
    }
    assert_eq!(
        served(Some(1_000_000_000), [account(1), account(2)], None, false),
        NONE
    );
    assert_eq!(served(None, [account(1), account(2)], None, false), NONE);
}

#[test]
fn episodes_publish_qualified_time_and_tail_before_sleep_without_counting_pauses() {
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
    let midnight_ms = DAY_SECONDS * 1_000;
    assert_eq!(emitted, [span(1, midnight_ms - 150, midnight_ms)]);
    assert_eq!(
        sample(301, Pressure::Idle),
        [span(1, midnight_ms, midnight_ms + 151)]
    );
    // The new grant is within the same burst. Only the writer handoff can
    // count before the long pause, regardless of when the next wake arrives.
    assert_eq!(sample(1200, Pressure::Saturated), []);
    assert_eq!(
        sample(40_000, Pressure::Idle),
        [span(1, midnight_ms + 1_050, midnight_ms + 1_055),]
    );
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
    assert_eq!(emitted, [span(1, 100_000, 100_150)]);
}

#[test]
fn pauses_preserve_pending_spans_but_cannot_restart_from_handoff() {
    let start = Instant::now();
    let mut tracker = Episodes::default();
    let sample = |ms| Sample {
        monotonic: start + Duration::from_millis(ms),
        utc: Duration::from_millis(100_000 + ms),
    };
    let a = [1; 16];
    let b = [2; 16];

    // Accumulate 100ms for `a` (including a zero-elapsed duplicate sample), then pause.
    let mut emitted = Vec::new();
    emitted.extend(tracker.observe(sample(0), Pressure::Saturated, &[a]));
    emitted.extend(tracker.observe(sample(0), Pressure::Saturated, &[a]));
    for ms in (5..=100).step_by(5) {
        emitted.extend(tracker.observe(sample(ms), Pressure::Saturated, &[a]));
    }
    emitted.extend(tracker.observe(sample(105), Pressure::Idle, &[]));
    assert_eq!(emitted, []);

    // An inactive account retained in the same second must not reactivate during `b`'s handoff.
    for ms in (110..=260).step_by(5) {
        emitted.extend(tracker.observe(sample(ms), Pressure::Saturated, &[b]));
        emitted.extend(tracker.observe(sample(ms + 2), Pressure::Handoff, &[a, b]));
    }
    assert_eq!(emitted, [span(2, 100_110, 100_260)]);

    // Only the two competing ranges count. Waiting for the other principal is free.
    emitted.clear();
    for ms in (270..=500).step_by(5) {
        emitted.extend(tracker.observe(sample(ms), Pressure::Saturated, &[a]));
    }
    assert_eq!(
        emitted,
        [
            span(2, 100_260, 100_267),
            span(1, 100_000, 100_105),
            span(1, 100_270, 100_315)
        ]
    );
}

#[test]
fn just_granted_priority_and_bandwidth_limited_writer_handoffs_both_meter() {
    // One-head offers leave only the competing head after a grant. With lookahead,
    // the same writer's successor is selected during the socket handoff. Using a
    // tight threshold window ensures neither Priority nor Standard/Lowest grant
    // turns drop a single refill interval.
    for competitor in [Attribution::Anonymous, account(2)] {
        for (rate, step_ms, lookahead, duration_ms) in [
            (1_000_000, 10, 1, 150),
            (12_500_000, 4, 3, 152),
            (37_500_000, 1, 3, 150),
        ] {
            one_grant_per_refill(rate, step_ms, lookahead, duration_ms, competitor);
        }
    }
}

fn one_grant_per_refill(
    rate: u64,
    step_ms: usize,
    lookahead: usize,
    duration_ms: u64,
    competitor: Attribution,
) {
    let access = Service::default();
    let mut state = State::new();
    let start = Instant::now();
    state.pacing.node.configure(Some(rate), start);
    for (id, priority_seconds) in [(1, 1), (2, 0)] {
        access.refresh(
            ISSUER,
            [id; 16],
            Entitlement {
                version: 1,
                day: 0,
                valid_until: 300,
                remaining_bytes: 1,
                remaining_priority_seconds: priority_seconds,
            },
            100,
        );
    }
    state.refresh_classes(&access, 100);
    let windows = [Arc::<WriteWindow>::default(), Arc::default()];
    let _occupied = windows.each_ref().map(|w| w.reserve(1).unwrap());
    let frame = rate * u64::try_from(step_ms).unwrap() / 1000;
    let lanes = [account(1), competitor]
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
    // Exactly one frame fits at each refill. Metering starts on the first claim at `step_ms`.
    let step = u64::try_from(step_ms).unwrap();
    state.pacing.node.charge(MAX_FRAME);
    for ms in (0..=duration_ms + step).step_by(step_ms) {
        let now = start + Duration::from_millis(ms);
        for lane in &lanes {
            state.offer(*lane, std::iter::repeat_n(frame, lookahead), now);
        }
        state.grant_pending(
            None,
            now,
            Some((
                ISSUER,
                Sample {
                    monotonic: now,
                    utc: Duration::from_millis(100_000 + ms),
                },
            )),
        );
        for window in &windows {
            drop(state.take(WriterId::from(window.as_ref())));
        }
    }
    assert_eq!(
        state.pending_priority,
        [span(1, 100_000 + step, 100_000 + step + duration_ms)],
        "rate {rate}, step {step_ms}, lookahead {lookahead}, competitor {competitor:?}"
    );
}

#[test]
fn unclaimed_competitor_grant_expires_without_billing_stalled_peer() {
    let access = Service::default();
    let mut state = State::new();
    let start = Instant::now();
    let rate = 12_500_000;
    state.pacing.node.configure(Some(rate), start);
    for (id, priority_seconds) in [(1, 1), (2, 0)] {
        access.refresh(
            ISSUER,
            [id; 16],
            Entitlement {
                version: 1,
                day: 0,
                valid_until: 300,
                remaining_bytes: 1,
                remaining_priority_seconds: priority_seconds,
            },
            100,
        );
    }
    state.refresh_classes(&access, 100);
    let windows = [Arc::<WriteWindow>::default(), Arc::default()];
    let _occupied = windows.each_ref().map(|w| w.reserve(1).unwrap());
    let lanes = [account(1), account(2)]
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
    let frame = rate * 4 / 1000;
    state.pacing.node.charge(MAX_FRAME);
    for ms in (0..=400).step_by(4) {
        let now = start + Duration::from_millis(ms);
        for lane in &lanes {
            state.offer(*lane, std::iter::repeat_n(frame, 3), now);
        }
        state.grant_pending(
            None,
            now,
            Some((
                ISSUER,
                Sample {
                    monotonic: now,
                    utc: Duration::from_millis(100_000 + ms),
                },
            )),
        );
        // Only the Priority actor claims grants; the Standard actor stalls on its first grant.
        drop(state.take(WriterId::from(windows[0].as_ref())));
    }
    assert_eq!(state.pending_priority, []);
}

#[test]
fn recent_competitor_grant_bridges_handoff_when_both_windows_are_full() {
    let access = Service::default();
    let mut state = State::new();
    let start = Instant::now();
    let rate = 12_500_000;
    let frame = rate * 2 / 1000; // 2ms of bandwidth per frame
    state.pacing.node.configure(Some(rate), start);
    for (id, priority_seconds) in [(1, 1), (2, 0)] {
        access.refresh(
            ISSUER,
            [id; 16],
            Entitlement {
                version: 1,
                day: 0,
                valid_until: 300,
                remaining_bytes: 1,
                remaining_priority_seconds: priority_seconds,
            },
            100,
        );
    }
    state.refresh_classes(&access, 100);
    let windows = [Arc::<WriteWindow>::default(), Arc::default()];
    let _occupied = windows.each_ref().map(|w| w.reserve(1).unwrap());
    let lanes = [account(1), account(2)]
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
    let mut both_full_handoffs = 0usize;
    state.pacing.node.charge(MAX_FRAME);
    for ms in (0..=152).step_by(2) {
        let now = start + Duration::from_millis(ms);
        let at = Sample {
            monotonic: now,
            utc: Duration::from_millis(100_000 + ms),
        };
        for lane in &lanes {
            state.offer(*lane, std::iter::repeat_n(frame, 3), now);
        }
        state.grant_pending(None, now, Some((ISSUER, at)));
        // On Standard's first WFQ turn (ms = 12), defer both actors across ms = 14
        // (Priority granted) and ms = 16 (Pressure::Handoff while both writers are full
        // and neither receives a grant in that pass), then drain and catch up at ms = 16.
        if ms == 12 || ms == 14 {
            assert!(state.is_bridging_handoff(now));
            continue;
        }
        let took_priority = state.take(WriterId::from(windows[0].as_ref())).is_some();
        let took_standard = state.take(WriterId::from(windows[1].as_ref())).is_some();
        if ms == 16 {
            assert!(state.is_bridging_handoff(now));
            assert!(took_priority && took_standard);
            both_full_handoffs += 1;
            state.grant_pending(None, now, Some((ISSUER, at)));
            for window in &windows {
                drop(state.take(WriterId::from(window.as_ref())));
            }
        }
    }
    assert_eq!(both_full_handoffs, 1);
    assert_eq!(state.pending_priority, [span(1, 100_002, 100_152)]);
}

#[test]
fn active_lanes_tracks_offer_grant_take_remove_and_reset() {
    let mut state = State::new();
    let now = Instant::now();
    let windows: [Arc<WriteWindow>; 3] = std::array::from_fn(|_| Arc::default());
    let [idle, first, second] = [1_u8, 2, 3].map(|i| {
        state
            .register(
                Key([i; 12], [0; 16], 1),
                account(i),
                Class::Priority,
                Arc::default(),
                Arc::clone(&windows[usize::from(i - 1)]),
            )
            .unwrap()
    });
    assert!(state.active_lanes().is_empty());
    state.assert_active_lanes_consistent();

    state.offer(idle, std::iter::empty(), now);
    assert!(state.active_lanes().is_empty());

    // Offering makes the lane active; granting moves the head to unclaimed without deactivating it.
    state.offer(first, std::iter::once(FRAME), now);
    assert_eq!(
        state.active_lanes().iter().copied().collect::<Vec<_>>(),
        [first]
    );
    state.assert_active_lanes_consistent();

    state.grant_pending(None, now, None);
    assert_eq!(
        state.active_lanes().iter().copied().collect::<Vec<_>>(),
        [first]
    );
    state.assert_active_lanes_consistent();

    let (taken, permit) = state.take(WriterId::from(windows[1].as_ref())).unwrap();
    assert_eq!(taken, first);
    drop(permit);
    assert!(state.active_lanes().is_empty());
    state.assert_active_lanes_consistent();

    state.offer(first, std::iter::repeat_n(FRAME, 2), now);
    state.offer(second, std::iter::once(FRAME), now);
    assert_eq!(
        state.active_lanes().iter().copied().collect::<Vec<_>>(),
        [first, second]
    );
    assert!(!state.remove(idle));
    assert!(state.remove(second));
    assert_eq!(
        state.active_lanes().iter().copied().collect::<Vec<_>>(),
        [first]
    );
    state.assert_active_lanes_consistent();

    state.reset();
    assert!(state.active_lanes().is_empty());
    state.assert_active_lanes_consistent();
}

#[test]
fn episodes_need_candidates_only_during_saturation_or_handoff_bridge() {
    let start = Instant::now();
    let mut tracker = Episodes::default();
    let sample = |ms| Sample {
        monotonic: start + Duration::from_millis(ms),
        utc: Duration::from_millis(100_000 + ms),
    };

    assert!(!tracker.needs_candidates(Pressure::Idle, start));
    assert!(!tracker.needs_candidates(Pressure::Handoff, start));
    assert!(tracker.needs_candidates(Pressure::Saturated, start));

    let mut emitted = Vec::new();
    for ms in (0..=145).step_by(5) {
        emitted.extend(tracker.observe(sample(ms), Pressure::Saturated, &[[1; 16]]));
    }
    assert!(tracker.needs_candidates(Pressure::Handoff, start + Duration::from_millis(149)));
    assert!(tracker.needs_candidates(Pressure::Handoff, start + Duration::from_millis(175)));
    assert!(!tracker.needs_candidates(Pressure::Handoff, start + Duration::from_millis(176)));
    assert!(!tracker.needs_candidates(Pressure::Idle, start + Duration::from_millis(146)));

    // Bridge for one non-renewable TICK from handoff entry, then let it expire
    // with an empty candidate slice: the pending episode accrues up to its
    // handoff deadline and publishes the qualified interval.
    emitted.extend(tracker.observe(sample(148), Pressure::Handoff, &[[1; 16]]));
    assert_eq!(emitted, []);
    assert!(tracker.needs_candidates(Pressure::Handoff, start + Duration::from_millis(152)));
    assert!(!tracker.needs_candidates(Pressure::Handoff, start + Duration::from_millis(153)));
    emitted.extend(tracker.observe(sample(154), Pressure::Handoff, &[]));
    assert_eq!(emitted, [span(1, 100_000, 100_153)]);
    assert!(!tracker.needs_candidates(Pressure::Handoff, start + Duration::from_millis(155)));
}

#[test]
fn resident_idle_lanes_stay_excluded_and_only_active_drop_reevaluates_contention() {
    let access = Service::default();
    let now_sec = super::super::now().unsigned_abs();
    access.refresh(
        ISSUER,
        [1; 16],
        Entitlement {
            version: 1,
            day: now_sec / DAY_SECONDS,
            valid_until: now_sec + 300,
            remaining_bytes: 1_000_000,
            remaining_priority_seconds: 600,
        },
        now_sec,
    );
    let usage = Collector::default();
    usage.configure(ISSUER);
    let governor = Governor::new(access, usage);
    governor.publish_capacity(Some(1_000_000), None, None, false, || ());

    let start = Instant::now();
    let mut state = governor.state.lock().unwrap();
    state.pacing.node.charge(MAX_FRAME);
    for seq in 1..=512_u64 {
        state
            .register(
                Key([9; 12], [0; 16], seq),
                Attribution::Anonymous,
                Class::Lowest,
                Arc::default(),
                Arc::default(),
            )
            .unwrap();
    }
    let priority_window = Arc::<WriteWindow>::default();
    let competitor_window = Arc::<WriteWindow>::default();
    let priority_id = state
        .register(
            Key([1; 12], [1; 16], 1),
            account(1),
            Class::Priority,
            Arc::default(),
            Arc::clone(&priority_window),
        )
        .unwrap();
    let competitor_id = state
        .register(
            Key([2; 12], [1; 16], 1),
            Attribution::Anonymous,
            Class::Lowest,
            Arc::default(),
            Arc::clone(&competitor_window),
        )
        .unwrap();
    let idle_id = state
        .register(
            Key([3; 12], [1; 16], 1),
            Attribution::Anonymous,
            Class::Lowest,
            Arc::default(),
            Arc::default(),
        )
        .unwrap();

    state.offer(priority_id, std::iter::repeat_n(FRAME, 2), start);
    state.offer(competitor_id, std::iter::repeat_n(FRAME, 2), start);
    state.grant_pending(None, start, Some((ISSUER, Sample::now(start))));
    assert_eq!(state.active_lanes().len(), 2);
    assert!(state.is_bridging_handoff(start));
    state.assert_active_lanes_consistent();
    drop(state);

    let idle_lease = LaneLease {
        id: idle_id,
        governor: governor.clone(),
    };
    let competitor_lease = LaneLease {
        id: competitor_id,
        governor: governor.clone(),
    };
    let priority_lease = LaneLease {
        id: priority_id,
        governor: governor.clone(),
    };

    drop(idle_lease);
    let state = governor.state.lock().unwrap();
    assert_eq!(state.active_lanes().len(), 2);
    assert!(state.is_bridging_handoff(start));
    drop(state);

    drop(competitor_lease);
    let state = governor.state.lock().unwrap();
    assert_eq!(
        state.active_lanes().iter().copied().collect::<Vec<_>>(),
        [priority_id]
    );
    assert!(!state.is_bridging_handoff(start));
    state.assert_active_lanes_consistent();
    drop(state);
    drop(priority_lease);
}

#[test]
fn active_lane_drop_refreshes_entitlement_classes_before_granting_and_metering() {
    let access = Service::default();
    let now_sec = super::super::now().unsigned_abs();
    let day = now_sec / DAY_SECONDS;
    for (id, priority_seconds) in [(1, 600), (2, 0)] {
        access.refresh(
            ISSUER,
            [id; 16],
            Entitlement {
                version: 1,
                day,
                valid_until: now_sec + 300,
                remaining_bytes: 1_000_000,
                remaining_priority_seconds: priority_seconds,
            },
            now_sec,
        );
    }
    let usage = Collector::default();
    usage.configure(ISSUER);
    let governor = Governor::new(access.clone(), usage);
    governor.publish_capacity(Some(10_000), None, None, false, || ());
    governor.exhaust_initial_public_credit();

    let start = Instant::now();
    let mut state = governor.state.lock().unwrap();
    let lane1 = state
        .register(
            Key([1; 12], [1; 16], 1),
            account(1),
            Class::Priority,
            Arc::default(),
            Arc::default(),
        )
        .unwrap();
    let lane2 = state
        .register(
            Key([2; 12], [1; 16], 1),
            account(2),
            Class::Standard,
            Arc::default(),
            Arc::default(),
        )
        .unwrap();
    let lane3 = state
        .register(
            Key([3; 12], [1; 16], 1),
            Attribution::Anonymous,
            Class::Lowest,
            Arc::default(),
            Arc::default(),
        )
        .unwrap();
    state.refresh_classes(&access, now_sec);
    for lane in [lane1, lane2, lane3] {
        state.offer(lane, std::iter::repeat_n(MAX_FRAME, 2), start);
    }
    state.grant_pending(None, start, Some((ISSUER, Sample::now(start))));
    assert!(state.is_episode_active([1; 16]));
    assert!(!state.is_episode_active([2; 16]));
    drop(state);

    let lease1 = LaneLease {
        id: lane1,
        governor: governor.clone(),
    };
    let lease2 = LaneLease {
        id: lane2,
        governor: governor.clone(),
    };
    let lease3 = LaneLease {
        id: lane3,
        governor: governor.clone(),
    };

    for (id, priority_seconds) in [(1, 0), (2, 600)] {
        assert!(access.refresh(
            ISSUER,
            [id; 16],
            Entitlement {
                version: 2,
                day,
                valid_until: now_sec + 300,
                remaining_bytes: 1_000_000,
                remaining_priority_seconds: priority_seconds,
            },
            now_sec,
        ));
    }

    drop(lease3);

    let state = governor.state.lock().unwrap();
    assert_eq!(state.lane_class(lane1), Class::Standard);
    assert_eq!(state.lane_class(lane2), Class::Priority);
    assert!(!state.is_episode_active([1; 16]));
    assert!(state.is_episode_active([2; 16]));
    drop(state);
    drop((lease1, lease2));
}
