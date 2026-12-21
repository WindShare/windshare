use super::*;
use crate::{
    config::CONNECTION_ATTEMPTS,
    node::access::{Policy, Service},
    test_support::{Fixture, connection},
};
use std::net::Ipv4Addr;
use std::time::Duration;
use windshare_relay_core::registration::{RegisterInit, Registration};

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
    request: Option<RoleRequest<'_>>,
) -> Result<Arc<Admission>, Refusal> {
    let lease = capacity.accept(
        source,
        share,
        connection(id),
        UnixMillis(0),
        AdmissionPriority::Authenticated,
    )?;
    if let Some(request) = request {
        lease.promote_role(request, AdmissionPriority::Authenticated)?;
    }
    Ok(lease)
}

fn fresh(registration: &Registration) -> RoleRequest<'_> {
    RoleRequest::Sender {
        mode: RegistrationMode::Fresh,
        registration,
    }
}

fn resume(registration: &Registration) -> RoleRequest<'_> {
    RoleRequest::Sender {
        mode: RegistrationMode::Resume,
        registration,
    }
}

fn registration_variant(base: &[u8], seed: u8) -> (ShareId, Registration) {
    use sha2::{Digest, Sha256};
    let mut encoded = base.to_vec();
    encoded[20] ^= seed;
    encoded[36] ^= seed;
    let derived = Sha256::new()
        .chain_update(b"windshare/v2 share-id\0")
        .chain_update(&encoded[36..52])
        .finalize();
    encoded[8..20].copy_from_slice(&derived[..12]);
    let registration = *RegisterInit::decode(&encoded).unwrap().registration();
    (registration.route().share_id(), registration)
}

#[test]
fn saturation_is_independent_in_both_directions_and_per_source() {
    let fixture = Fixture::new();
    let share = fixture.identity().share;
    let reg = *RegisterInit::decode(&fixture.bytes("registerInitB64"))
        .unwrap()
        .registration();
    let cap = capacity(2);
    let sender = open(&cap, LOCAL, share, 1, Some(fresh(&reg))).unwrap();
    assert!(matches!(
        open(&cap, LOCAL, share, 2, Some(fresh(&reg))),
        Err(Refusal::Source(Pool::Sender))
    ));
    let second = open(&cap, OTHER, share, 3, Some(fresh(&reg))).unwrap();
    assert!(matches!(
        open(&cap, OTHER, share, 4, Some(fresh(&reg))),
        Err(Refusal::Global(Pool::Sender))
    ));
    let receiver = open(&cap, LOCAL, share, 5, Some(RoleRequest::Receiver)).unwrap();
    assert!(matches!(
        open(&cap, LOCAL, share, 6, Some(RoleRequest::Receiver)),
        Err(Refusal::Source(Pool::Receiver))
    ));
    let peer = open(&cap, OTHER, share, 7, Some(RoleRequest::Receiver)).unwrap();
    assert!(matches!(
        open(&cap, OTHER, share, 8, Some(RoleRequest::Receiver)),
        Err(Refusal::Global(Pool::Receiver))
    ));
    let stop = open(&cap, OTHER, share, 9, None).unwrap();
    receiver
        .promote_role(fresh(&reg), AdmissionPriority::Authenticated)
        .unwrap();
    sender
        .promote_role(RoleRequest::Receiver, AdmissionPriority::Authenticated)
        .unwrap();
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
    let replacement = open(&cap, LOCAL, share, 10, Some(fresh(&reg))).unwrap();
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
    let reg = *RegisterInit::decode(&fixture.bytes("registerInitB64"))
        .unwrap()
        .registration();
    let mut held: Vec<_> = (1..=48)
        .map(|id| open(&cap, LOCAL, share, id, Some(fresh(&reg))).unwrap())
        .collect();
    assert!(matches!(
        open(&cap, LOCAL, share, 49, Some(fresh(&reg))),
        Err(Refusal::PublicCeiling)
    ));
    held.extend(
        (50..66).map(|id| open(&cap, LOCAL, share, id, Some(RoleRequest::Receiver)).unwrap()),
    );
    assert!(matches!(
        open(&cap, LOCAL, share, 66, Some(RoleRequest::Receiver)),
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
    owner
        .promote_role(fresh(&reg), AdmissionPriority::Owner)
        .unwrap();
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
    assert!(open(&cap, LOCAL, share, 67, Some(fresh(&reg))).is_err());
    assert!(open(&cap, LOCAL, share, 68, Some(RoleRequest::Receiver)).is_ok());
    drop((owner, held));
    assert_eq!(cap.state.lock().unwrap().public, Usage::default());
}

#[test]
fn matching_resume_replaces_full_sender_on_same_ip_and_across_roaming_ips() {
    let fixture = Fixture::new();
    let share = fixture.identity().share;
    let reg = *RegisterInit::decode(&fixture.bytes("registerInitB64"))
        .unwrap()
        .registration();
    for (replacement_source, original_closes_first) in
        [(LOCAL, true), (LOCAL, false), (OTHER, true), (OTHER, false)]
    {
        let cap = capacity(1);
        let original = open(&cap, LOCAL, share, 1, Some(fresh(&reg))).unwrap();
        let lower_priority = cap
            .accept(
                replacement_source,
                share,
                connection(8),
                UnixMillis(0),
                AdmissionPriority::Anonymous,
            )
            .unwrap();
        assert!(
            lower_priority
                .promote_role(resume(&reg), AdmissionPriority::Anonymous)
                .is_err()
        );
        drop(lower_priority);
        let replacement = open(&cap, replacement_source, share, 3, Some(resume(&reg))).unwrap();
        assert!(open(&cap, replacement_source, share, 4, Some(resume(&reg))).is_err());
        // Handover tracks overlaps separately from formal sender occupancy and
        // releases the control slot immediately so STOP and handshakes stay free.
        assert_eq!(cap.snapshot().controls.in_use, 0);
        assert_eq!(cap.snapshot().senders.in_use, 1);
        {
            let state = cap.state.lock().unwrap();
            assert_eq!(state.senders.overlaps(), 1);
            assert_eq!(state.senders.source_overlaps(replacement_source), 1);
            assert_eq!(state.sources[&LOCAL].senders, 1);
            assert_eq!(state.sources[&replacement_source].senders, 1);
        }
        let receiver = open(&cap, LOCAL, share, 5, Some(RoleRequest::Receiver)).unwrap();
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
            assert_eq!(state.senders.overlaps(), 0);
            assert_eq!(state.senders.source_overlaps(replacement_source), 0);
            assert_eq!(state.sources[&survivor_source].senders, 1);
            if survivor_source != LOCAL {
                assert_eq!(state.sources[&LOCAL].senders, 0);
            }
        }
        assert!(open(&cap, survivor_source, share, 6, Some(fresh(&reg))).is_err());
        drop((last, receiver));
        let state = cap.state.lock().unwrap();
        assert_eq!(state.total, Usage::default());
        assert_eq!(state.public, Usage::default());
        assert_eq!(state.senders.overlaps(), 0);
        assert_eq!(state.senders.public_overlaps(), 0);
        assert!(state.sources.is_empty());
        drop(state);
    }
}

#[test]
fn cross_ip_handover_enforces_destination_per_source_limit_without_toctou() {
    let fixture = Fixture::new();
    let base = fixture.bytes("registerInitB64");
    let (share_a, reg_a) = registration_variant(&base, 1);
    let (share_b, reg_b) = registration_variant(&base, 2);
    let (share_c, reg_c) = registration_variant(&base, 3);
    let (share_d, reg_d) = registration_variant(&base, 4);
    let (share_e, reg_e) = registration_variant(&base, 5);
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
    let sender_a = open(&cap, LOCAL, share_a, 1, Some(fresh(&reg_a))).unwrap();
    let sender_b = open(&cap, OTHER, share_b, 2, Some(fresh(&reg_b))).unwrap();
    let sender_c = open(&cap, THIRD, share_c, 3, Some(fresh(&reg_c))).unwrap();
    let sender_e = open(&cap, THIRD, share_e, 4, Some(fresh(&reg_e))).unwrap();
    // OTHER has 1 / 2 senders, so share_a can roam into OTHER; doing so must charge
    // OTHER immediately (2 / 2) so a fresh sender on OTHER cannot race in before
    // sender_a closes and push OTHER past senders_per_source.
    let roamed = open(&cap, OTHER, share_a, 5, Some(resume(&reg_a))).unwrap();
    assert_eq!(cap.snapshot().senders.in_use, 4);
    assert_eq!(cap.state.lock().unwrap().senders.overlaps(), 1);
    assert_eq!(cap.state.lock().unwrap().sources[&OTHER].senders, 2);
    // Free two global slots so formal global senders (2) < limit (4) while OTHER
    // remains at its 2 / 2 per-source ceiling despite having 1 roamed overlap.
    drop((sender_c, sender_e));
    assert_eq!(cap.snapshot().senders.in_use, 2);
    assert!(matches!(
        open(&cap, OTHER, share_d, 6, Some(fresh(&reg_d))),
        Err(Refusal::Source(Pool::Sender))
    ));
    drop(sender_a);
    assert_eq!(cap.state.lock().unwrap().senders.overlaps(), 0);
    assert_eq!(cap.state.lock().unwrap().sources[&OTHER].senders, 2);
    drop((roamed, sender_b));
    assert!(cap.state.lock().unwrap().sources.is_empty());
}

#[test]
fn public_ceiling_handover_preserves_reserved_receiver_slots_and_bounds_overlaps() {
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
    let base = fixture.bytes("registerInitB64");
    let variants: Vec<_> = (1..=48)
        .map(|seed| registration_variant(&base, seed))
        .collect();
    let mut originals: Vec<_> = variants
        .iter()
        .enumerate()
        .map(|(i, (share, reg))| open(&cap, LOCAL, *share, i as u64 + 1, Some(fresh(reg))).unwrap())
        .collect();
    // Public sender ceiling is 48, so 48.div_ceil(8) = 6 concurrent public
    // overlaps are allowed while the 7th is refused and all 16 reserved
    // receiver slots stay intact.
    let overlaps: Vec<_> = variants[..6]
        .iter()
        .enumerate()
        .map(|(i, (share, reg))| {
            open(&cap, OTHER, *share, 100 + i as u64, Some(resume(reg))).unwrap()
        })
        .collect();
    assert_eq!(cap.snapshot().public.unwrap().senders, 48);
    assert_eq!(cap.state.lock().unwrap().senders.public_overlaps(), 6);
    let (seventh_share, seventh_reg) = variants[6];
    assert!(matches!(
        open(&cap, OTHER, seventh_share, 107, Some(resume(&seventh_reg))),
        Err(Refusal::PublicCeiling)
    ));
    let (extra_share, extra_reg) = registration_variant(&base, 99);
    assert!(matches!(
        open(&cap, LOCAL, extra_share, 108, Some(fresh(&extra_reg))),
        Err(Refusal::PublicCeiling)
    ));
    let receivers: Vec<_> = (200..216)
        .map(|id| open(&cap, LOCAL, variants[0].0, id, Some(RoleRequest::Receiver)).unwrap())
        .collect();
    assert!(matches!(
        open(&cap, LOCAL, variants[0].0, 216, Some(RoleRequest::Receiver)),
        Err(Refusal::PublicCeiling)
    ));
    assert_eq!(
        (originals.len(), overlaps.len(), receivers.len()),
        (48, 6, 16)
    );
    // Dropping a non-overlapping original frees a formal public sender slot
    // immediately even while all 6 handover overlaps are still open.
    originals.pop();
    let replacement_public = open(&cap, LOCAL, extra_share, 109, Some(fresh(&extra_reg))).unwrap();
    drop((replacement_public, overlaps, receivers, originals));
    assert_eq!(cap.state.lock().unwrap().public, Usage::default());
    assert_eq!(cap.state.lock().unwrap().senders.public_overlaps(), 0);
}

#[test]
fn handover_limits_scale_with_sender_budgets_independently_of_controls() {
    let fixture = Fixture::new();
    let base = fixture.bytes("registerInitB64");
    // Minimal control limits (controls = 1, controls_per_source = 1) must still
    // permit live sender handover because overlaps charge Pool::Sender directly.
    let minimal = Capacity::new(
        ConnectionLimits {
            senders: 1,
            receivers: 1,
            controls: 1,
            senders_per_source: 1,
            receivers_per_source: 1,
            controls_per_source: 1,
        },
        CONNECTION_ATTEMPTS,
        UnixMillis(0),
    )
    .unwrap();
    let (share, reg) = registration_variant(&base, 1);
    let original = open(&minimal, LOCAL, share, 1, Some(fresh(&reg))).unwrap();
    let replacement = open(&minimal, LOCAL, share, 2, Some(resume(&reg))).unwrap();
    assert_eq!(minimal.snapshot().controls.in_use, 0);
    assert_eq!(minimal.snapshot().senders.in_use, 1);
    assert_eq!(minimal.state.lock().unwrap().senders.overlaps(), 1);
    drop((original, replacement));
    assert!(minimal.state.lock().unwrap().sources.is_empty());

    // senders = 32, senders_per_source = 32 yields 32 / 8 = 4 simultaneous
    // overlaps from one NAT IP even when controls = 4, controls_per_source = 4.
    let cap = Capacity::new(
        ConnectionLimits {
            senders: 32,
            receivers: 4,
            controls: 4,
            senders_per_source: 32,
            receivers_per_source: 4,
            controls_per_source: 4,
        },
        CONNECTION_ATTEMPTS,
        UnixMillis(0),
    )
    .unwrap();
    let shares: Vec<_> = (1..=28)
        .map(|seed| registration_variant(&base, seed))
        .collect();
    let originals: Vec<_> = shares
        .iter()
        .enumerate()
        .map(|(i, (share, reg))| open(&cap, LOCAL, *share, i as u64 + 1, Some(fresh(reg))).unwrap())
        .collect();
    // 28 / 32 is the Authenticated threshold for senders = 32.
    let pending: Vec<_> = shares[..4]
        .iter()
        .enumerate()
        .map(|(i, (share, _))| {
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
    for (lease, (_, reg)) in pending.iter().zip(&shares[..4]) {
        lease
            .promote_role(resume(reg), AdmissionPriority::Authenticated)
            .unwrap();
    }
    assert_eq!(cap.snapshot().controls.in_use, 0);
    assert_eq!(cap.snapshot().senders.in_use, 28);
    assert_eq!(cap.state.lock().unwrap().senders.overlaps(), 4);
    // 5th concurrent handover from the same IP exceeds 32.div_ceil(8) = 4.
    assert!(open(&cap, LOCAL, shares[4].0, 200, Some(resume(&shares[4].1))).is_err());
    drop(originals);
    assert_eq!(cap.snapshot().senders.in_use, 4);
    assert_eq!(cap.state.lock().unwrap().senders.overlaps(), 0);
    drop(pending);
    assert!(cap.state.lock().unwrap().sources.is_empty());
}

#[test]
fn mismatched_route_share_and_unrelated_registrations_cannot_poison_handover() {
    let fixture = Fixture::new();
    let base = fixture.bytes("registerInitB64");
    let (share_a, reg_a) = registration_variant(&base, 1);
    let (share_b, reg_b) = registration_variant(&base, 2);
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
    let owner_a = open(&cap, LOCAL, share_a, 1, Some(fresh(&reg_a))).unwrap();
    // Connection upgraded for share_b promoting a registration for share_a must
    // fail closed without consuming sender slots, polluting refusals, or entering handover.
    let misrouted = cap
        .accept(
            OTHER,
            share_b,
            connection(2),
            UnixMillis(0),
            AdmissionPriority::Owner,
        )
        .unwrap();
    assert_eq!(
        misrouted.promote_role(fresh(&reg_a), AdmissionPriority::Owner),
        Err(Refusal::ShareMismatch)
    );
    assert_eq!(cap.snapshot().senders.in_use, 1);
    assert_eq!(cap.snapshot().senders.refusals, 0);
    assert_eq!(cap.snapshot().controls.in_use, 1);
    drop(misrouted);

    // An unrelated registration for share_a (different instance) occupying the
    // remaining sender slot must not block owner_a's matching RESUME.
    let mut same_share_bytes = fixture.bytes("registerInitB64");
    same_share_bytes[20] ^= 1;
    same_share_bytes[36] ^= 1;
    {
        use sha2::{Digest, Sha256};
        let derived = Sha256::new()
            .chain_update(b"windshare/v2 share-id\0")
            .chain_update(&same_share_bytes[36..52])
            .finalize();
        same_share_bytes[8..20].copy_from_slice(&derived[..12]);
        same_share_bytes[20] ^= 0xff;
    }
    let forged_same_share = *RegisterInit::decode(&same_share_bytes)
        .unwrap()
        .registration();
    assert_eq!(forged_same_share.route().share_id(), share_a);
    let bystander = open(&cap, OTHER, share_a, 3, Some(fresh(&forged_same_share))).unwrap();
    assert_eq!(cap.snapshot().senders.in_use, 2);
    assert!(open(&cap, LOCAL, share_b, 4, Some(fresh(&reg_b))).is_err());
    let resumed = open(&cap, LOCAL, share_a, 5, Some(resume(&reg_a))).unwrap();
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

#[test]
fn refusal_counts_classify_every_refusal_variant_independently() {
    let mut counts = RefusalCounts::default();
    for reason in [
        Refusal::Global(Pool::Sender),
        Refusal::Source(Pool::Sender),
        Refusal::Global(Pool::Receiver),
        Refusal::Source(Pool::Receiver),
        Refusal::Global(Pool::Control),
        Refusal::Source(Pool::Control),
        Refusal::AttemptRate,
        Refusal::PublicCeiling,
        Refusal::ShareMismatch,
    ] {
        counts.record(reason);
    }
    assert_eq!(
        counts,
        RefusalCounts {
            senders: 2,
            receivers: 2,
            controls: 2,
            attempt_rate: 1,
            public: 1,
        }
    );
    assert_eq!(counts.for_pool(Pool::Sender), 2);
    assert_eq!(counts.for_pool(Pool::Receiver), 2);
    assert_eq!(counts.for_pool(Pool::Control), 2);
}
