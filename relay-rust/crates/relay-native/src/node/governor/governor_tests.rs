use super::*;
use crate::node::access::{Authorization, Bearer, Policy, Service, TrustedIssuer};
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use ed25519_dalek::SigningKey;
use windshare_relay_access::{
    entitlement::{Allowance, DAY_SECONDS, ENTITLEMENT_LIFETIME, Entitlement},
    ticket::Ticket,
    trust::Generation,
};
use windshare_relay_core::identifiers::ShareId;

#[test]
fn governor_reclassification_updates_class_once_per_transition() {
    const NO_CHANGES: &[Reclassification] = &[];
    let access = Service::default();
    let now = super::super::now().unsigned_abs();
    let issuer = [8; 32];
    let account = [9; 16];
    let attribution = Attribution::Account {
        issuer,
        account,
        credential: [4; 16],
    };
    let day = now / DAY_SECONDS;
    assert!(access.refresh(
        issuer,
        account,
        Entitlement {
            version: 1,
            day,
            valid_until: now + ENTITLEMENT_LIFETIME,
            remaining_bytes: 1_024,
            remaining_priority_seconds: 600,
        },
        now,
    ));

    let governor = Governor::new(access.clone(), Collector::default());
    let mut state = governor.state.lock().unwrap();
    let key = Key([9; 12], [2; 16], 1);
    let id = state
        .register(
            key,
            attribution,
            Class::Priority,
            Arc::default(),
            Arc::default(),
        )
        .unwrap();
    state
        .register(
            key,
            attribution,
            Class::Priority,
            Arc::default(),
            Arc::default(),
        )
        .unwrap();
    state.refresh_classes(&access, now);
    state.offer(id, std::iter::once(1_000), Instant::now());
    assert_eq!(state.refresh_classes(&access, now).reclassified, NO_CHANGES);

    for (version, bytes, seconds, from, to, allowance) in [
        (
            2,
            100,
            0,
            Class::Priority,
            Class::Standard,
            Allowance::PrioritySpent,
        ),
        (3, 0, 300, Class::Standard, Class::Lowest, Allowance::Spent),
        (
            4,
            100,
            300,
            Class::Lowest,
            Class::Priority,
            Allowance::Available,
        ),
    ] {
        assert!(access.refresh(
            issuer,
            account,
            Entitlement {
                version,
                day,
                valid_until: now + ENTITLEMENT_LIFETIME,
                remaining_bytes: bytes,
                remaining_priority_seconds: seconds
            },
            now
        ));
        let reclassified = state.refresh_classes(&access, now).reclassified;
        assert_eq!(
            reclassified,
            [Reclassification {
                principal: attribution.principal(key.0),
                from,
                decision: SchedulingDecision::Authority(allowance),
                applied_at: now
            }]
        );
        for effect in reclassified {
            assert_eq!(effect.decision.class(), to);
            effect.log();
        }
        assert_eq!(state.refresh_classes(&access, now).reclassified, NO_CHANGES);
    }
    drop(state);
}

#[test]
fn ticket_admission_reclassifies_existing_lanes_in_same_second_without_waking_actors() {
    const NO_CHANGES: &[Reclassification] = &[];
    let now = super::super::now().unsigned_abs();
    let day = now / DAY_SECONDS;
    let root = SigningKey::from_bytes(&[1; 32]);
    let key = SigningKey::from_bytes(&[2; 32]);
    let generation = Generation {
        issuer: root.verifying_key().to_bytes(),
        number: 1,
        key: key.verifying_key().to_bytes(),
        not_before: now - 100,
        expires_at: now + DAY_SECONDS,
    };
    let access = Service::default();
    access
        .configure(Policy {
            trusted_issuers: vec![TrustedIssuer {
                root: URL_SAFE_NO_PAD.encode(generation.issuer),
                certificate: URL_SAFE_NO_PAD.encode(generation.certify(&root).unwrap()),
            }],
            ..Policy::default()
        })
        .unwrap();

    let ticket = |version, remaining_priority_seconds| Ticket {
        issuer: generation.issuer,
        key_id: generation.number,
        account: [9; 16],
        credential: [4; 16],
        issued_at: now,
        expires_at: now + 3600,
        entitlement: Entitlement {
            version,
            day,
            valid_until: now + ENTITLEMENT_LIFETIME,
            remaining_bytes: 1_024,
            remaining_priority_seconds,
        },
    };
    let upgrade = ticket(1, 600);
    let attribution = upgrade.attribution();
    let principal = attribution.principal([1; 12]);

    let governor = Governor::new(access.clone(), Collector::default());
    let mut state = governor.state.lock().unwrap();
    let start = Instant::now();
    state.pacing.node.configure(Some(100_000), start);
    let windows = [Arc::<WriteWindow>::default(), Arc::default()];
    let lane1 = state
        .register(
            Key([1; 12], [1; 16], 1),
            attribution,
            access.class(attribution, now).0,
            Arc::default(),
            Arc::clone(&windows[0]),
        )
        .unwrap();
    assert_eq!(state.refresh_classes(&access, now).reclassified, NO_CHANGES);
    state.offer(lane1, std::iter::repeat_n(1_000, 2), start);

    let changes = access.changes();
    let bearer = Bearer::new(&URL_SAFE_NO_PAD.encode(upgrade.issue(generation, &key).unwrap()));
    assert!(matches!(
        access.authorize(ShareId::new([2; 12]).unwrap(), Some(&bearer), now),
        Authorization::Granted {
            class: Class::Priority,
            ..
        }
    ));
    assert!(!changes.has_changed().unwrap());

    let lane2 = state
        .register(
            Key([2; 12], [1; 16], 1),
            attribution,
            access.class(attribution, now).0,
            Arc::default(),
            Arc::clone(&windows[1]),
        )
        .unwrap();
    assert_eq!(
        state.refresh_classes(&access, now).reclassified,
        [Reclassification {
            principal,
            from: Class::Lowest,
            decision: SchedulingDecision::Authority(Allowance::Available),
            applied_at: now
        }]
    );
    assert_eq!(state.refresh_classes(&access, now).reclassified, NO_CHANGES);

    // Alternating republish across the pre-existing and newly registered lanes must keep
    // the account stably in `Priority` rather than oscillating back to `Lowest`.
    state.offer(lane2, std::iter::repeat_n(1_000, 2), start);
    state.grant_pending(None, start + Duration::from_millis(50), None);
    for window in &windows {
        while let Some((_, permit)) = state.take(WriterId::from(window.as_ref())) {
            drop(permit);
        }
    }
    assert_eq!(
        state.refresh_classes(&access, now + 1).reclassified,
        NO_CHANGES
    );

    let downgrade = ticket(2, 0);
    let downgrade_bearer =
        Bearer::new(&URL_SAFE_NO_PAD.encode(downgrade.issue(generation, &key).unwrap()));
    assert!(matches!(
        access.authorize(
            ShareId::new([3; 12]).unwrap(),
            Some(&downgrade_bearer),
            now + 1
        ),
        Authorization::Granted {
            class: Class::Standard,
            ..
        }
    ));
    assert!(!changes.has_changed().unwrap());
    assert_eq!(
        state.refresh_classes(&access, now + 1).reclassified,
        [Reclassification {
            principal,
            from: Class::Priority,
            decision: SchedulingDecision::Authority(Allowance::PrioritySpent),
            applied_at: now + 1
        }]
    );
    drop(state);
}

#[test]
fn uncapped_contributing_governor_enables_adaptive_preemption_and_releases_when_owner_idles() {
    let governor = Governor::new(Service::default(), Collector::default());
    governor.publish_capacity(None, None, None, true, || ());
    assert!(governor.paced.load(Ordering::Acquire));
    assert_eq!(governor.preemption_mode(), "adaptive");
    assert_eq!(governor.capacity(), None);

    let mut state = governor.state.lock().unwrap();
    let start = Instant::now();
    assert_eq!(state.pacing.public.capacity(), None);
    let _ = state.pacing.observe_wire(&governor.egress, start);
    drop(state);

    // Egress recording stays active so contending owner traffic triggers dynamic public pacing.
    governor.record_egress(|| true, 1_000_000);
    governor.record_egress(|| false, 2_000_000);

    let mut state = governor.state.lock().unwrap();
    let after_probe = start + Duration::from_millis(250);
    let transition = state.pacing.observe_wire(&governor.egress, after_probe);
    assert!(transition.is_some());
    assert_eq!(state.pacing.public.capacity(), Some(4_000_000));

    // Once owner traffic stops, public pacing clears back to unlimited.
    let after_idle = after_probe + Duration::from_millis(250);
    let _ = state.pacing.observe_wire(&governor.egress, after_idle);
    assert_eq!(state.pacing.public.capacity(), None);
    drop(state);

    // Turning off contribution without a static cap disables preemption and pacing.
    governor.publish_capacity(None, None, None, false, || ());
    assert!(!governor.paced.load(Ordering::Acquire));
    assert_eq!(governor.preemption_mode(), "disabled");
}

#[test]
fn uncapped_public_flows_never_stall_behind_another_writers_handoff() {
    let governor = Governor::new(Service::default(), Collector::default());
    governor.publish_capacity(None, None, None, true, || ());
    let mut state = governor.state.lock().unwrap();
    let start = Instant::now();
    let slow_window = Arc::<WriteWindow>::default();
    let fast_window = Arc::<WriteWindow>::default();
    let slow = state
        .register(
            Key([1; 12], [1; 16], 1),
            Attribution::Anonymous,
            Class::Lowest,
            Arc::default(),
            Arc::clone(&slow_window),
        )
        .unwrap();
    let fast = state
        .register(
            Key([2; 12], [1; 16], 1),
            Attribution::Anonymous,
            Class::Lowest,
            Arc::default(),
            Arc::clone(&fast_window),
        )
        .unwrap();

    // Fill slow's full write window with unclaimed grants, then keep offering frames to fast.
    state.offer(slow, std::iter::repeat_n(2_048, 4), start);
    state.offer(fast, std::iter::repeat_n(2_048, 4), start);
    state.grant_pending(None, start, None);

    let mut fast_granted = 0;
    while let Some((_, permit)) = state.take(WriterId::from(fast_window.as_ref())) {
        fast_granted += 1;
        drop(permit);
        state.offer(fast, std::iter::repeat_n(2_048, 4 - fast_granted), start);
        state.grant_pending(None, start, None);
    }
    assert_eq!(fast_granted, 4);
    drop(state);
}

#[test]
fn adaptive_preemption_reclaims_low_uplink_through_governor_pacing() {
    use std::collections::VecDeque;

    const LINK_BYTES_PER_SECOND: u64 = 1_250_000; // 10 Mbps shared host uplink
    const LINK_BYTES_PER_TICK: u64 = LINK_BYTES_PER_SECOND * 5 / 1_000;

    for (static_cap, frame_bytes) in [
        (None, 16 * 1024),
        (None, MAX_FRAME),
        (Some(6_250_000), MAX_FRAME),
    ] {
        let governor = Governor::new(Service::default(), Collector::default());
        governor.publish_capacity(None, static_cap, None, true, || ());
        let mut state = governor.state.lock().unwrap();
        let start = Instant::now();
        let window = Arc::<WriteWindow>::default();
        let writer = WriterId::from(window.as_ref());
        let public = state
            .register(
                Key([4; 12], [1; 16], 1),
                Attribution::Anonymous,
                Class::Lowest,
                Arc::default(),
                Arc::clone(&window),
            )
            .unwrap();
        let _ = state.pacing.observe_wire(&governor.egress, start);

        let mut in_flight: VecDeque<(u64, WritePermit)> = VecDeque::new();
        let mut phases = Vec::new();
        let mut recover_initial_grants = Vec::new();
        let mut owner_bytes_protected = 0_u64;
        let mut public_bytes_protected = 0_u64;

        // Run 6 seconds (1200 ticks of 5 ms): baseline contention -> Probe -> Tracking ->
        // Hold (2 s) -> Restore -> Recover -> Hold, exercising both backoff entry paths.
        for step in 1..=1_200_u64 {
            let now = start + Duration::from_millis(step * 5);

            // Emulate 50/50 wire contention when public has frames queued in its socket
            // write window; any unused share is immediately absorbed by the backlogged owner.
            let mut public_wire = 0_u64;
            let mut public_budget = LINK_BYTES_PER_TICK / 2;
            while public_budget > 0 {
                let Some((remaining, _)) = in_flight.front_mut() else {
                    break;
                };
                let sent = (*remaining).min(public_budget);
                *remaining -= sent;
                public_wire += sent;
                public_budget -= sent;
                if *remaining == 0 {
                    let _ = in_flight.pop_front();
                }
            }
            let owner_wire = LINK_BYTES_PER_TICK - public_wire;
            governor.record_egress(|| true, owner_wire);
            governor.record_egress(|| false, public_wire);

            let transition = state.pacing.observe_wire(&governor.egress, now);
            let entered_recover = transition.is_some_and(|t| t.phase == "recover");
            if let Some(t) = transition {
                phases.push((t.previous_phase, t.phase));
            }

            state.offer(public, std::iter::repeat_n(frame_bytes, 3), now);
            state.grant_pending(None, now, None);
            let mut granted_now = 0_u64;
            while let Some((_, permit)) = state.take(writer) {
                granted_now += frame_bytes;
                in_flight.push_back((frame_bytes, permit));
            }
            if entered_recover {
                recover_initial_grants.push(granted_now);
            }
            if step >= 200 {
                owner_bytes_protected += owner_wire;
                public_bytes_protected += public_wire;
            }
        }

        assert!(
            phases.contains(&("probe", "tracking")),
            "cap={static_cap:?} frame={frame_bytes}: probe must succeed on 10 Mbps link, got {phases:?}"
        );
        assert!(
            phases.iter().any(|&(_, phase)| phase == "hold"),
            "cap={static_cap:?} frame={frame_bytes}: preemption must settle into hold, got {phases:?}"
        );
        assert!(
            phases.contains(&("restore", "recover")),
            "cap={static_cap:?} frame={frame_bytes}: restore must confirm contention and recover, got {phases:?}"
        );
        assert!(
            recover_initial_grants.iter().all(|&bytes| bytes == 0),
            "cap={static_cap:?} frame={frame_bytes}: recover must not inject cold-start burst, got {recover_initial_grants:?}"
        );
        assert!(
            !phases.iter().any(|&(_, phase)| phase == "idle"),
            "cap={static_cap:?} frame={frame_bytes}: active owner must not false-release to idle, got {phases:?}"
        );
        assert!(
            owner_bytes_protected > public_bytes_protected * 2,
            "cap={static_cap:?} frame={frame_bytes}: owner should reclaim majority of uplink ({owner_bytes_protected} vs {public_bytes_protected})"
        );

        // Once owner idles, public pacing releases cleanly back to the configured cap.
        let idle_at = start + Duration::from_millis(1_200 * 5 + 250);
        let _ = state.pacing.observe_wire(&governor.egress, idle_at);
        assert_eq!(state.pacing.public.capacity(), static_cap);
        drop(state);
    }
}

#[test]
fn unpaced_and_owner_handoff_do_not_enqueue_into_scheduler() {
    const FRAME_BYTES: u64 = 2_048;
    const BACKLOG_FRAMES: usize = crate::config::SUBMITTED_DATA_FRAMES + 2;

    let start = Instant::now();

    // Uncapped contributing node: public flows are unpaced while owner is idle, so a full
    // window with unclaimed grants must not re-enqueue the flow into the scheduler.
    let uncapped = Governor::new(Service::default(), Collector::default());
    uncapped.publish_capacity(None, None, None, true, || ());
    let mut state = uncapped.state.lock().unwrap();
    let uncapped_window = Arc::<WriteWindow>::default();
    let uncapped_lane = state
        .register(
            Key([1; 12], [1; 16], 1),
            Attribution::Anonymous,
            Class::Lowest,
            Arc::default(),
            Arc::clone(&uncapped_window),
        )
        .unwrap();
    state.offer(
        uncapped_lane,
        std::iter::repeat_n(FRAME_BYTES, BACKLOG_FRAMES),
        start,
    );
    state.grant_pending(None, start, None);
    assert!(!state.waiting());
    state.offer(
        uncapped_lane,
        std::iter::repeat_n(FRAME_BYTES, BACKLOG_FRAMES),
        start,
    );
    assert!(!state.waiting());
    for _ in 0..crate::config::SUBMITTED_DATA_FRAMES {
        assert!(
            state
                .take(WriterId::from(uncapped_window.as_ref()))
                .is_some()
        );
    }
    drop(state);

    // Paced node: Owner flows remain unpaced during handoff, while paced public flows still
    // retain their scheduler turn across the actor handoff window.
    let paced = Governor::new(Service::default(), Collector::default());
    paced.publish_capacity(Some(10_000_000), None, None, false, || ());
    let mut state = paced.state.lock().unwrap();
    let owner_window = Arc::<WriteWindow>::default();
    let owner_lane = state
        .register(
            Key([2; 12], [1; 16], 1),
            Attribution::Credential {
                principal: [7; 16],
                credential: [7; 16],
            },
            Class::Owner,
            Arc::default(),
            Arc::clone(&owner_window),
        )
        .unwrap();
    state.offer(
        owner_lane,
        std::iter::repeat_n(FRAME_BYTES, BACKLOG_FRAMES),
        start,
    );
    state.grant_pending(None, start, None);
    assert!(!state.waiting());
    state.offer(
        owner_lane,
        std::iter::repeat_n(FRAME_BYTES, BACKLOG_FRAMES),
        start,
    );
    assert!(!state.waiting());
    for _ in 0..crate::config::SUBMITTED_DATA_FRAMES {
        assert!(state.take(WriterId::from(owner_window.as_ref())).is_some());
    }

    let public_lane = state
        .register(
            Key([3; 12], [1; 16], 1),
            Attribution::Anonymous,
            Class::Lowest,
            Arc::default(),
            Arc::default(),
        )
        .unwrap();
    state.offer(
        public_lane,
        std::iter::repeat_n(FRAME_BYTES, BACKLOG_FRAMES),
        start,
    );
    state.grant_pending(None, start, None);
    assert!(state.waiting());
    drop(state);
}

#[test]
fn multi_flow_unpaced_handoff_does_not_requeue_shared_window_peers() {
    const FRAME_BYTES: u64 = 2_048;
    const SHARED_FLOWS: u8 = 31;

    let governor = Governor::new(Service::default(), Collector::default());
    governor.publish_capacity(None, None, None, true, || ());
    let mut state = governor.state.lock().unwrap();
    let start = Instant::now();
    let shared_window = Arc::<WriteWindow>::default();
    let writer = WriterId::from(shared_window.as_ref());
    let lanes: Vec<_> = (1..=SHARED_FLOWS)
        .map(|seq| {
            state
                .register(
                    Key([9; 12], [1; 16], u64::from(seq)),
                    Attribution::Anonymous,
                    Class::Lowest,
                    Arc::default(),
                    Arc::clone(&shared_window),
                )
                .unwrap()
        })
        .collect();

    // First pass fills SUBMITTED_DATA_FRAMES = 2 slots across the shared window; claiming one
    // grant leaves one frame in flight and one unclaimed grant (full window, awaiting_actor).
    for &lane in &lanes {
        state.offer(lane, std::iter::repeat_n(FRAME_BYTES, 2), start);
    }
    state.grant_pending(Some(writer), start, None);
    let (first_lane, first_permit) = state.take(writer).expect("first grant");
    assert!(!state.waiting());

    // Mirror Actor::pump's second Governor::take call: none of the 31 flows should enqueue while
    // the shared window is still full with an unclaimed grant.
    for &lane in &lanes {
        let remaining = if lane == first_lane { 1 } else { 2 };
        state.offer(lane, std::iter::repeat_n(FRAME_BYTES, remaining), start);
    }
    assert!(!state.waiting());
    state.grant_pending(Some(writer), start, None);
    let (second_lane, second_permit) = state.take(writer).expect("second grant");
    assert_ne!(second_lane, first_lane);

    // Once both permits complete, the shared window becomes writable and serves waiting peers.
    drop((first_permit, second_permit));
    for &lane in &lanes {
        state.offer(lane, std::iter::once(FRAME_BYTES), start);
    }
    assert!(state.waiting());
    state.grant_pending(Some(writer), start, None);
    assert!(state.take(writer).is_some());
    drop(state);
}

#[test]
fn capped_non_preempting_governor_stays_disabled_and_skips_egress_attribution() {
    let governor = Governor::new(Service::default(), Collector::default());
    governor.publish_capacity(Some(10_000_000), None, Some(20_000_000), false, || ());
    assert!(governor.paced.load(Ordering::Acquire));
    assert!(!governor.preempting.load(Ordering::Acquire));
    assert_eq!(governor.preemption_mode(), "disabled");
    assert_eq!(governor.capacity(), Some(10_000_000));

    // Static-only pacing must not invoke the owner attribution closure on socket writes.
    governor.record_egress(
        || panic!("owner attribution must be skipped when preemption is disabled"),
        65_536,
    );

    let start = Instant::now();
    let mut state = governor.state.lock().unwrap();
    assert_eq!(state.pacing.public.capacity(), Some(10_000_000));
    assert_eq!(state.pacing.observe_wire(&governor.egress, start), None);
    assert_eq!(
        state
            .pacing
            .observe_wire(&governor.egress, start + Duration::from_millis(250)),
        None
    );
    assert_eq!(state.pacing.public.capacity(), Some(10_000_000));
    drop(state);

    // Enabling preemption activates hinted mode and resumes egress recording.
    governor.publish_capacity(Some(10_000_000), None, Some(20_000_000), true, || ());
    assert!(governor.paced.load(Ordering::Acquire));
    assert!(governor.preempting.load(Ordering::Acquire));
    assert_eq!(governor.preemption_mode(), "hinted");
    let mut evaluated = false;
    governor.record_egress(
        || {
            evaluated = true;
            true
        },
        65_536,
    );
    assert!(evaluated);
}

#[test]
fn publish_capacity_refreshes_owner_classes_before_granting_pending_frames() {
    let principal_a = [1; 16];
    let principal_b = [2; 16];
    let access = Service::default();
    access
        .configure(Policy {
            owner_principals: vec![principal_a],
            ..Policy::default()
        })
        .unwrap();

    let governor = Governor::new(access.clone(), Collector::default());
    governor.publish_capacity(Some(100_000), None, None, false, || ());
    governor.exhaust_initial_public_credit();

    let window_a = Arc::<WriteWindow>::default();
    let window_b = Arc::<WriteWindow>::default();
    let mut state = governor.state.lock().unwrap();
    let now = Instant::now();
    let lane_a = state
        .register(
            Key([1; 12], [1; 16], 1),
            Attribution::Credential {
                principal: principal_a,
                credential: [1; 16],
            },
            Class::Owner,
            Arc::default(),
            Arc::clone(&window_a),
        )
        .unwrap();
    let lane_b = state
        .register(
            Key([2; 12], [1; 16], 1),
            Attribution::Credential {
                principal: principal_b,
                credential: [2; 16],
            },
            Class::Priority,
            Arc::default(),
            Arc::clone(&window_b),
        )
        .unwrap();
    state.offer(lane_a, std::iter::once(MAX_FRAME), now);
    state.offer(lane_b, std::iter::once(MAX_FRAME), now);
    drop(state);

    let prepared = access
        .prepare_policy(
            Policy {
                owner_principals: vec![principal_b],
                ..Policy::default()
            },
            Vec::new(),
        )
        .unwrap();
    governor.publish_capacity(Some(200_000), None, None, false, || {
        let _ = access.publish_policy(None, Some(prepared));
    });

    let mut state = governor.state.lock().unwrap();
    assert_eq!(state.lane_class(lane_a), Class::Priority);
    assert_eq!(state.lane_class(lane_b), Class::Owner);
    assert!(state.take(WriterId::from(window_b.as_ref())).is_some());
    assert!(state.take(WriterId::from(window_a.as_ref())).is_none());
    assert!(state.waiting());
    drop(state);
}
