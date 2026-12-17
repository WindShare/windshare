use super::*;
use crate::{
    config::CONNECTION_ATTEMPTS,
    node::access::{Policy, Service},
    test_support::{Fixture, connection},
};
use std::net::Ipv4Addr;
use std::time::Duration;
use windshare_relay_core::registration::RegisterInit;

const LOCAL: IpAddr = IpAddr::V4(Ipv4Addr::LOCALHOST);
const OTHER: IpAddr = IpAddr::V4(Ipv4Addr::new(192, 0, 2, 1));
const THIRD: IpAddr = IpAddr::V4(Ipv4Addr::new(198, 51, 100, 1));

fn capacity(slots: usize) -> Arc<Capacity> {
    Capacity::new(
        ConnectionLimits {
            senders: slots,
            receivers: slots,
            senders_per_source: 1,
            receivers_per_source: 1,
            ..ConnectionLimits::default()
        },
        CONNECTION_ATTEMPTS,
        UnixMillis(0),
    )
    .unwrap()
}

fn open(
    capacity: &Arc<Capacity>,
    source: IpAddr,
    share: ShareId,
    id: u64,
    frame: &[u8],
) -> Result<Arc<Admission>, Refusal> {
    let lease = capacity.accept(
        source,
        share,
        connection(id),
        UnixMillis(0),
        AdmissionPriority::Authenticated,
    )?;
    lease.inspect(frame)?;
    Ok(lease)
}

fn register_variant(base: &[u8], seed: u8) -> (ShareId, Vec<u8>, Vec<u8>) {
    use sha2::{Digest, Sha256};
    let mut fresh = base.to_vec();
    fresh[20] ^= seed;
    fresh[36] ^= seed;
    let derived = Sha256::new()
        .chain_update(b"windshare/v2 share-id\0")
        .chain_update(&fresh[36..52])
        .finalize();
    fresh[8..20].copy_from_slice(&derived[..12]);
    let mut resume = fresh.clone();
    resume[5] = 1;
    let share = RegisterInit::decode(&fresh)
        .unwrap()
        .registration()
        .route()
        .share_id();
    (share, fresh, resume)
}

#[test]
fn saturation_is_independent_in_both_directions_and_per_source() {
    let fixture = Fixture::new();
    let share = fixture.identity().share;
    let register = fixture.bytes("registerInitB64");
    let join = fixture.bytes("joinB64");
    let cap = capacity(2);
    let sender = open(&cap, LOCAL, share, 1, &register).unwrap();
    assert!(matches!(
        open(&cap, LOCAL, share, 2, &register),
        Err(Refusal::Source(Pool::Sender))
    ));
    let second = open(&cap, OTHER, share, 3, &register).unwrap();
    assert!(matches!(
        open(&cap, OTHER, share, 4, &register),
        Err(Refusal::Global(Pool::Sender))
    ));
    let receiver = open(&cap, LOCAL, share, 5, &join).unwrap();
    assert!(matches!(
        open(&cap, LOCAL, share, 6, &join),
        Err(Refusal::Source(Pool::Receiver))
    ));
    let peer = open(&cap, OTHER, share, 7, &join).unwrap();
    assert!(matches!(
        open(&cap, OTHER, share, 8, &join),
        Err(Refusal::Global(Pool::Receiver))
    ));
    let stop = open(&cap, OTHER, share, 9, &fixture.bytes("stopInitB64")).unwrap();
    receiver.inspect(&register).unwrap();
    sender.inspect(&join).unwrap();
    let usage = cap.snapshot();
    assert_eq!(
        (
            usage.senders.in_use,
            usage.receivers.in_use,
            usage.controls.in_use
        ),
        (2, 2, 1)
    );
    assert_eq!((usage.senders.refusals, usage.receivers.refusals), (2, 2));
    assert!(usage.public.is_none());
    drop(sender);
    let replacement = open(&cap, LOCAL, share, 10, &register).unwrap();
    drop((receiver, second, peer, stop, replacement));
    let state = cap.state.lock().unwrap();
    assert_eq!(state.public, Usage::default());
    assert_eq!(state.total, Usage::default());
    assert!(state.sources.is_empty());
    drop(state);
}

#[test]
fn public_ceiling_reserves_joins_without_distorting_pool_thresholds() {
    let cap = Capacity::new(
        ConnectionLimits::default(),
        CONNECTION_ATTEMPTS,
        UnixMillis(0),
    )
    .unwrap();
    let service = Service::default();
    service
        .configure(Policy {
            public_connections: 64,
            ..Policy::default()
        })
        .unwrap();
    assert!(cap.access.set(service).is_ok());
    let fixture = Fixture::new();
    let share = fixture.identity().share;
    let register = fixture.bytes("registerInitB64");
    let join = fixture.bytes("joinB64");
    let mut held: Vec<_> = (1..=48)
        .map(|id| open(&cap, LOCAL, share, id, &register).unwrap())
        .collect();
    assert!(matches!(
        open(&cap, LOCAL, share, 49, &register),
        Err(Refusal::PublicCeiling)
    ));
    held.extend((50..66).map(|id| open(&cap, LOCAL, share, id, &join).unwrap()));
    assert!(matches!(
        open(&cap, LOCAL, share, 66, &join),
        Err(Refusal::PublicCeiling)
    ));
    let owner = cap
        .accept(
            OTHER,
            share,
            connection(69),
            UnixMillis(0),
            AdmissionPriority::Owner,
        )
        .unwrap();
    owner.inspect(&register).unwrap();
    let snapshot = cap.snapshot();
    // Pool thresholds reflect static node pool capacity even when owner traffic
    // and a public contribution ceiling are both active.
    assert_eq!(snapshot.senders.authenticated_limit, 448);
    assert_eq!(snapshot.receivers.authenticated_limit, 224);
    assert_eq!(snapshot.senders.refusals, 0);
    assert_eq!(snapshot.receivers.refusals, 0);
    let public = snapshot.public.expect("configured public ceiling");
    assert_eq!(
        (
            public.senders,
            public.receivers,
            public.limit,
            public.sender_limit,
            public.refusals
        ),
        (48, 16, 64, 48, 2)
    );
    held.pop();
    assert!(open(&cap, LOCAL, share, 67, &register).is_err());
    assert!(open(&cap, LOCAL, share, 68, &join).is_ok());
    drop((owner, held));
    assert_eq!(cap.state.lock().unwrap().public, Usage::default());
}

#[test]
fn matching_resume_replaces_full_sender_on_same_ip_and_across_roaming_ips() {
    let fixture = Fixture::new();
    let share = fixture.identity().share;
    let register = fixture.bytes("registerInitB64");
    let resume = fixture.bytes("resumeInitB64");
    for (replacement_source, original_closes_first) in
        [(LOCAL, true), (LOCAL, false), (OTHER, true), (OTHER, false)]
    {
        let cap = capacity(1);
        let original = open(&cap, LOCAL, share, 1, &register).unwrap();
        let lower_priority = cap
            .accept(
                replacement_source,
                share,
                connection(8),
                UnixMillis(0),
                AdmissionPriority::Anonymous,
            )
            .unwrap();
        assert!(lower_priority.inspect(&resume).is_err());
        drop(lower_priority);
        let replacement = open(&cap, replacement_source, share, 3, &resume).unwrap();
        assert!(open(&cap, replacement_source, share, 4, &resume).is_err());
        // Handover charges the sender pool directly and releases the control slot
        // immediately so STOP and handshakes are never starved by live overlaps.
        assert_eq!(cap.snapshot().controls.in_use, 0);
        assert_eq!(cap.snapshot().senders.in_use, 2);
        let receiver = open(&cap, LOCAL, share, 5, &fixture.bytes("joinB64")).unwrap();
        let (first, last) = if original_closes_first {
            (original, replacement)
        } else {
            (replacement, original)
        };
        drop(first);
        assert_eq!(cap.snapshot().controls.in_use, 0);
        assert_eq!(cap.snapshot().senders.in_use, 1);
        let survivor_source = if original_closes_first {
            replacement_source
        } else {
            LOCAL
        };
        {
            let state = cap.state.lock().unwrap();
            assert_eq!(state.sources[&survivor_source].senders, 1);
            if survivor_source != LOCAL {
                assert_eq!(state.sources[&LOCAL].senders, 0);
            }
        }
        assert!(open(&cap, survivor_source, share, 6, &register).is_err());
        drop((last, receiver));
        let state = cap.state.lock().unwrap();
        assert_eq!(state.total, Usage::default());
        assert_eq!(state.public, Usage::default());
        assert!(state.sources.is_empty());
        drop(state);
    }
}

#[test]
fn cross_ip_handover_enforces_destination_per_source_limit_without_toctou() {
    let fixture = Fixture::new();
    let base = fixture.bytes("registerInitB64");
    let (share_a, reg_a, resume_a) = register_variant(&base, 1);
    let (share_b, reg_b, _) = register_variant(&base, 2);
    let (share_c, reg_c, _) = register_variant(&base, 3);
    let (share_d, reg_d, _) = register_variant(&base, 4);
    let (share_e, reg_e, _) = register_variant(&base, 5);
    let cap = Capacity::new(
        ConnectionLimits {
            senders: 4,
            receivers: 4,
            senders_per_source: 2,
            receivers_per_source: 2,
            ..ConnectionLimits::default()
        },
        CONNECTION_ATTEMPTS,
        UnixMillis(0),
    )
    .unwrap();
    let sender_a = open(&cap, LOCAL, share_a, 1, &reg_a).unwrap();
    let sender_b = open(&cap, OTHER, share_b, 2, &reg_b).unwrap();
    let sender_c = open(&cap, THIRD, share_c, 3, &reg_c).unwrap();
    let sender_e = open(&cap, THIRD, share_e, 4, &reg_e).unwrap();
    // OTHER has 1 / 2 senders, so share_a can roam into OTHER; doing so must charge
    // OTHER immediately (2 / 2) so a fresh sender on OTHER cannot race in before
    // sender_a closes and push OTHER past senders_per_source.
    let roamed = open(&cap, OTHER, share_a, 5, &resume_a).unwrap();
    assert_eq!(cap.state.lock().unwrap().sources[&OTHER].senders, 2);
    // Free two global slots so total.senders (3) < global limit (4) while OTHER
    // remains at its 2 / 2 per-source ceiling.
    drop((sender_c, sender_e));
    assert!(matches!(
        open(&cap, OTHER, share_d, 6, &reg_d),
        Err(Refusal::Source(Pool::Sender))
    ));
    drop(sender_a);
    assert_eq!(cap.state.lock().unwrap().sources[&OTHER].senders, 2);
    drop((roamed, sender_b));
    assert!(cap.state.lock().unwrap().sources.is_empty());
}

#[test]
fn public_ceiling_handover_preserves_reserved_receiver_slots() {
    let cap = Capacity::new(
        ConnectionLimits::default(),
        CONNECTION_ATTEMPTS,
        UnixMillis(0),
    )
    .unwrap();
    let service = Service::default();
    service
        .configure(Policy {
            public_connections: 64,
            ..Policy::default()
        })
        .unwrap();
    assert!(cap.access.set(service).is_ok());
    let fixture = Fixture::new();
    let share_a = fixture.identity().share;
    let fresh_a = fixture.bytes("registerInitB64");
    let resume_a = fixture.bytes("resumeInitB64");
    let (share_b, fresh_b, _) = register_variant(&fresh_a, 2);
    let join = fixture.bytes("joinB64");
    let first = open(&cap, LOCAL, share_a, 1, &fresh_a).unwrap();
    let senders: Vec<_> = (2..=48)
        .map(|id| open(&cap, LOCAL, share_b, id, &fresh_b).unwrap())
        .collect();
    // Overlapping RESUME for share_a temporarily raises public.senders to 49,
    // yet all 16 reserved receiver slots must remain available while fresh
    // senders stay blocked.
    let replacement = open(&cap, OTHER, share_a, 49, &resume_a).unwrap();
    assert!(matches!(
        open(&cap, LOCAL, share_b, 50, &fresh_b),
        Err(Refusal::PublicCeiling)
    ));
    let receivers: Vec<_> = (51..=66)
        .map(|id| open(&cap, LOCAL, share_a, id, &join).unwrap())
        .collect();
    assert!(matches!(
        open(&cap, LOCAL, share_a, 67, &join),
        Err(Refusal::PublicCeiling)
    ));
    assert_eq!((senders.len(), receivers.len()), (47, 16));
    drop((first, replacement, receivers, senders));
    assert_eq!(cap.state.lock().unwrap().public, Usage::default());
}

#[test]
fn stop_connection_cannot_be_reclassified_by_a_later_join_frame() {
    let fixture = Fixture::new();
    let share = fixture.identity().share;
    let cap = capacity(1);
    let existing_receiver = open(&cap, LOCAL, share, 1, &fixture.bytes("joinB64")).unwrap();
    let stop = open(&cap, OTHER, share, 2, &fixture.bytes("stopInitB64")).unwrap();
    // A malformed second JOIN frame on a STOP connection must stay in control
    // rather than trying to promote or incrementing receiver refusals.
    stop.inspect(&fixture.bytes("joinB64")).unwrap();
    let snapshot = cap.snapshot();
    assert_eq!(snapshot.controls.in_use, 1);
    assert_eq!(snapshot.receivers.in_use, 1);
    assert_eq!(snapshot.receivers.refusals, 0);
    drop((stop, existing_receiver));
    assert!(cap.state.lock().unwrap().sources.is_empty());
}

#[test]
fn multi_share_concurrent_resumes_and_small_control_limits_allow_handover() {
    let fixture = Fixture::new();
    let base = fixture.bytes("registerInitB64");
    let cap = Capacity::new(
        ConnectionLimits {
            senders: 4,
            receivers: 4,
            controls: 32,
            senders_per_source: 4,
            receivers_per_source: 4,
            controls_per_source: 8,
        },
        CONNECTION_ATTEMPTS,
        UnixMillis(0),
    )
    .unwrap();
    let shares: Vec<_> = (1..=4).map(|seed| register_variant(&base, seed)).collect();
    let originals: Vec<_> = shares
        .iter()
        .enumerate()
        .map(|(i, (share, fresh, _))| open(&cap, LOCAL, *share, i as u64 + 1, fresh).unwrap())
        .collect();
    // Simulate 4 simultaneous incoming control handshakes from the same NAT IP
    // before any of the 4 shares deliver their RESUME frames.
    let pending: Vec<_> = shares
        .iter()
        .enumerate()
        .map(|(i, (share, _, _))| {
            cap.accept(
                LOCAL,
                *share,
                connection(100 + i as u64),
                UnixMillis(0),
                AdmissionPriority::Authenticated,
            )
            .unwrap()
        })
        .collect();
    for (lease, (_, _, resume)) in pending.iter().zip(&shares) {
        lease.inspect(resume).unwrap();
    }
    assert_eq!(cap.snapshot().controls.in_use, 0);
    assert_eq!(cap.snapshot().senders.in_use, 8);
    drop(originals);
    assert_eq!(cap.snapshot().controls.in_use, 0);
    assert_eq!(cap.snapshot().senders.in_use, 4);
    drop(pending);
    assert!(cap.state.lock().unwrap().sources.is_empty());

    // Even small control limits (controls = 2, controls_per_source = 2) preserve 1 handover.
    let small = Capacity::new(
        ConnectionLimits {
            senders: 1,
            receivers: 1,
            controls: 2,
            senders_per_source: 1,
            receivers_per_source: 1,
            controls_per_source: 2,
        },
        CONNECTION_ATTEMPTS,
        UnixMillis(0),
    )
    .unwrap();
    let (share, fresh, resume) = &shares[0];
    let original = open(&small, LOCAL, *share, 1, fresh).unwrap();
    let replacement = open(&small, LOCAL, *share, 2, resume).unwrap();
    drop((original, replacement));
    assert!(small.state.lock().unwrap().sources.is_empty());
}

#[test]
fn mismatched_route_share_and_unrelated_registrations_cannot_poison_handover() {
    let fixture = Fixture::new();
    let base = fixture.bytes("registerInitB64");
    let (share_a, fresh_a, resume_a) = register_variant(&base, 1);
    let (share_b, fresh_b, _) = register_variant(&base, 2);
    let cap = Capacity::new(
        ConnectionLimits {
            senders: 2,
            receivers: 2,
            senders_per_source: 2,
            receivers_per_source: 2,
            ..ConnectionLimits::default()
        },
        CONNECTION_ATTEMPTS,
        UnixMillis(0),
    )
    .unwrap();
    let owner_a = open(&cap, LOCAL, share_a, 1, &fresh_a).unwrap();
    // Connection upgraded for share_b sending a frame naming share_a must not
    // consume sender/receiver slots or enter share_a's handover table.
    let misrouted = cap
        .accept(
            OTHER,
            share_b,
            connection(2),
            UnixMillis(0),
            AdmissionPriority::Owner,
        )
        .unwrap();
    misrouted.inspect(&fresh_a).unwrap();
    assert_eq!(cap.snapshot().senders.in_use, 1);
    assert_eq!(cap.snapshot().controls.in_use, 1);
    drop(misrouted);

    // An unrelated registration for share_a (different instance/resume token hash)
    // occupying the remaining sender slot must not block owner_a's matching RESUME.
    let mut forged_same_share = fresh_a;
    forged_same_share[20] ^= 0xff;
    let bystander = open(&cap, OTHER, share_a, 3, &forged_same_share).unwrap();
    assert_eq!(cap.snapshot().senders.in_use, 2);
    assert!(open(&cap, LOCAL, share_b, 4, &fresh_b).is_err());
    let resumed = open(&cap, LOCAL, share_a, 5, &resume_a).unwrap();
    drop((owner_a, bystander, resumed));
    assert!(cap.state.lock().unwrap().sources.is_empty());
}

#[test]
fn attempt_rate_refusals_do_not_increment_control_pool_refusals() {
    let share = Fixture::new().identity().share;
    let cap = Capacity::new(
        ConnectionLimits::default(),
        AttemptRate {
            burst: 1,
            refill: Duration::from_secs(10),
        },
        UnixMillis(0),
    )
    .unwrap();
    let first = cap
        .accept(
            LOCAL,
            share,
            connection(1),
            UnixMillis(0),
            AdmissionPriority::Owner,
        )
        .unwrap();
    assert_eq!(
        cap.accept(
            OTHER,
            share,
            connection(2),
            UnixMillis(0),
            AdmissionPriority::Owner
        )
        .err(),
        Some(Refusal::AttemptRate)
    );
    let snapshot = cap.snapshot();
    assert_eq!(snapshot.controls.refusals, 0);
    assert_eq!(snapshot.attempt_rate_refusals, 1);
    drop(first);
}

#[test]
fn metrics_observe_listener_lifetime_and_priority_reserves() {
    let metrics = crate::node::Runtime::default();
    let cap = Capacity::new(
        ConnectionLimits::default(),
        CONNECTION_ATTEMPTS,
        UnixMillis(0),
    )
    .unwrap();
    metrics.metrics.observe_capacity(&cap);
    let snapshot = metrics.snapshot().connections.unwrap();
    assert_eq!(
        (
            snapshot.senders.authenticated_limit,
            snapshot.receivers.authenticated_limit,
            snapshot.controls.authenticated_limit
        ),
        (448, 224, 28)
    );
    assert_eq!(
        (
            snapshot.senders.anonymous_limit,
            snapshot.receivers.anonymous_limit,
            snapshot.controls.anonymous_limit
        ),
        (384, 192, 24)
    );
    assert_eq!(snapshot.attempt_rate_refusals, 0);
    assert!(snapshot.public.is_none());
    drop(cap);
    assert!(metrics.snapshot().connections.is_none());
}
