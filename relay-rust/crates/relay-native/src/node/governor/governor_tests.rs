use super::*;
use crate::node::access::{Authorization, Bearer, Policy, Service, TrustedIssuer};
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use ed25519_dalek::SigningKey;
use windshare_relay_access::{
    entitlement::{DAY_SECONDS, ENTITLEMENT_LIFETIME, Entitlement},
    ticket::Ticket,
    trust::Generation,
};
use windshare_relay_core::identifiers::ShareId;

#[test]
fn governor_reclassification_updates_class_once_per_transition() {
    const NO_CHANGES: &[(Principal, Class, Class)] = &[];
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
    assert_eq!(state.refresh_classes(&access, now), NO_CHANGES);

    for (version, bytes, seconds, from, to) in [
        (2, 100, 0, Class::Priority, Class::Standard),
        (3, 0, 300, Class::Standard, Class::Lowest),
        (4, 100, 300, Class::Lowest, Class::Priority),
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
        let reclassified = state.refresh_classes(&access, now);
        assert_eq!(reclassified, [(attribution.principal(key.0), from, to)]);
        log_reclassifications(reclassified);
        assert_eq!(state.refresh_classes(&access, now), NO_CHANGES);
    }
    drop(state);
}

#[test]
fn ticket_admission_reclassifies_existing_lanes_in_same_second_without_waking_actors() {
    const NO_CHANGES: &[(Principal, Class, Class)] = &[];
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
    assert_eq!(state.refresh_classes(&access, now), NO_CHANGES);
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
        state.refresh_classes(&access, now),
        [(principal, Class::Lowest, Class::Priority)]
    );
    assert_eq!(state.refresh_classes(&access, now), NO_CHANGES);

    // Alternating republish across the pre-existing and newly registered lanes must keep
    // the account stably in `Priority` rather than oscillating back to `Lowest`.
    state.offer(lane2, std::iter::repeat_n(1_000, 2), start);
    state.grant_pending(None, start + Duration::from_millis(50), None);
    for window in &windows {
        while let Some((_, permit)) = state.take(WriterId::from(window.as_ref())) {
            drop(permit);
        }
    }
    assert_eq!(state.refresh_classes(&access, now + 1), NO_CHANGES);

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
        state.refresh_classes(&access, now + 1),
        [(principal, Class::Priority, Class::Standard)]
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
    let _ = state.grant_pending(None, start, None);

    let mut fast_granted = 0;
    while let Some((_, permit)) = state.take(WriterId::from(fast_window.as_ref())) {
        fast_granted += 1;
        drop(permit);
        state.offer(fast, std::iter::repeat_n(2_048, 4 - fast_granted), start);
        let _ = state.grant_pending(None, start, None);
    }
    assert_eq!(fast_granted, 4);
    drop(state);
}
