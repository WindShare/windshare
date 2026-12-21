use super::*;
use crate::{
    node::access::{Policy, Service},
    test_support::{Fixture, connection},
};
use std::{net::Ipv4Addr, time::Duration};
use windshare_relay_core::registration::{RegisterInit, Registration};

const LOCAL: IpAddr = IpAddr::V4(Ipv4Addr::LOCALHOST);
const OTHER: IpAddr = IpAddr::V4(Ipv4Addr::new(192, 0, 2, 1));
const THIRD: IpAddr = IpAddr::V4(Ipv4Addr::new(198, 51, 100, 1));

fn high_burst_capacity(limits: ConnectionLimits) -> Arc<Capacity> {
    Capacity::new(
        limits,
        AttemptRate {
            burst: 4096,
            refill: Duration::from_secs(1),
        },
        UnixMillis(0),
    )
    .unwrap()
}

fn open(
    capacity: &Arc<Capacity>,
    source: IpAddr,
    share: ShareId,
    id: u64,
    priority: AdmissionPriority,
    request: RoleRequest<'_>,
) -> Result<Arc<Admission>, Refusal> {
    let lease = capacity.accept(source, share, connection(id), UnixMillis(0), priority)?;
    lease.promote_role(request, priority)?;
    Ok(lease)
}

const fn fresh(registration: &Registration) -> RoleRequest<'_> {
    RoleRequest::Sender {
        mode: RegistrationMode::Fresh,
        registration,
    }
}

const fn resume(registration: &Registration) -> RoleRequest<'_> {
    RoleRequest::Sender {
        mode: RegistrationMode::Resume,
        registration,
    }
}

fn registration_variant(base: &[u8], seed: u16) -> (ShareId, Registration) {
    use sha2::{Digest, Sha256};
    let mut encoded = base.to_vec();
    let [hi, lo] = seed.to_be_bytes();
    encoded[20] ^= hi;
    encoded[21] ^= lo;
    encoded[36] ^= hi;
    encoded[37] ^= lo;
    let derived = Sha256::new()
        .chain_update(b"windshare/v2 share-id\0")
        .chain_update(&encoded[36..52])
        .finalize();
    encoded[8..20].copy_from_slice(&derived[..12]);
    let registration = *RegisterInit::decode(&encoded).unwrap().registration();
    (registration.route().share_id(), registration)
}

fn source_ip(index: usize) -> IpAddr {
    IpAddr::V4(Ipv4Addr::new(
        10,
        0,
        u8::try_from((index / 250) + 1).unwrap(),
        u8::try_from((index % 250) + 1).unwrap(),
    ))
}

fn assert_clean(cap: &Arc<Capacity>) {
    let state = cap.state.lock().unwrap();
    assert_eq!(state.total, Usage::default());
    assert_eq!(state.public, Usage::default());
    assert_eq!(state.senders.overlaps(), 0);
    assert_eq!(state.senders.public_overlaps(), 0);
    assert!(state.sources.is_empty());
    drop(state);
}

fn capacity_with_public_limit(
    limits: ConnectionLimits,
    public_connections: usize,
) -> Arc<Capacity> {
    let cap = high_burst_capacity(limits);
    let service = Service::default();
    service
        .configure(Policy {
            public_connections,
            ..Policy::default()
        })
        .unwrap();
    assert!(cap.access.set(service).is_ok());
    cap
}

#[test]
fn global_handover_overlaps_preserve_priority_reserves_and_tier_overlap_caps() {
    let base = Fixture::new().bytes("registerInitB64");
    let cap = high_burst_capacity(ConnectionLimits::default());
    let variants: Vec<_> = (1u16..=516)
        .map(|seed| registration_variant(&base, seed))
        .collect();
    let mut next_id = 1u64;
    let mut admit = |ip, (share, reg): (ShareId, Registration), priority, is_resume| {
        let id = next_id;
        next_id += 1;
        let req = if is_resume { resume(&reg) } else { fresh(&reg) };
        open(&cap, ip, share, id, priority, req)
    };

    let mut held = Vec::new();
    let tiers = [
        (AdmissionPriority::Anonymous, 0..384, 48, 0, 6, 384, 48),
        (
            AdmissionPriority::Authenticated,
            384..448,
            8,
            10,
            2,
            448,
            56,
        ),
        (AdmissionPriority::Owner, 448..512, 8, 20, 2, 512, 64),
    ];
    for (priority, range, overlap_count, ip_base, ip_spread, formal_total, overlap_total) in tiers {
        let start = range.start;
        for (i, &variant) in variants[range].iter().enumerate() {
            held.push(admit(source_ip(ip_base + i % ip_spread), variant, priority, false).unwrap());
        }
        assert_eq!(
            admit(source_ip(ip_base + 9), variants[514], priority, false).err(),
            Some(Refusal::Global(Pool::Sender))
        );
        for (i, &variant) in variants[start..start + overlap_count].iter().enumerate() {
            held.push(admit(source_ip(ip_base + i % ip_spread), variant, priority, true).unwrap());
        }
        assert_eq!(
            admit(
                source_ip(ip_base + overlap_count % ip_spread),
                variants[start + overlap_count],
                priority,
                true
            )
            .err(),
            Some(Refusal::Global(Pool::Sender))
        );
        assert_eq!(cap.snapshot().senders.in_use, formal_total);
        assert_eq!(cap.state.lock().unwrap().senders.overlaps(), overlap_total);
    }

    drop(held);
    assert_clean(&cap);
}

#[test]
fn per_source_handover_overlaps_preserve_priority_reserves_and_tier_caps() {
    let base = Fixture::new().bytes("registerInitB64");
    let cap = high_burst_capacity(ConnectionLimits::default());
    let variants: Vec<_> = (1u16..=132)
        .map(|seed| registration_variant(&base, seed))
        .collect();
    let mut next_id = 1u64;
    let mut admit = |ip, (share, reg): (ShareId, Registration), priority, is_resume| {
        let id = next_id;
        next_id += 1;
        let req = if is_resume { resume(&reg) } else { fresh(&reg) };
        open(&cap, ip, share, id, priority, req)
    };

    let mut held = Vec::new();
    let tiers = [
        (AdmissionPriority::Anonymous, 0..96, 12, 96, 12),
        (AdmissionPriority::Authenticated, 96..112, 2, 112, 14),
        (AdmissionPriority::Owner, 112..128, 2, 128, 16),
    ];
    for (priority, range, overlap_count, expected_source, expected_overlaps) in tiers {
        let start = range.start;
        for &variant in &variants[range] {
            held.push(admit(LOCAL, variant, priority, false).unwrap());
        }
        assert_eq!(
            admit(LOCAL, variants[129], priority, false).err(),
            Some(Refusal::Source(Pool::Sender))
        );
        for &variant in &variants[start..start + overlap_count] {
            held.push(admit(LOCAL, variant, priority, true).unwrap());
        }
        assert_eq!(
            admit(LOCAL, variants[start + overlap_count], priority, true).err(),
            Some(Refusal::Source(Pool::Sender))
        );
        let state = cap.state.lock().unwrap();
        assert_eq!(state.sources[&LOCAL].senders, expected_source);
        assert_eq!(state.senders.source_overlaps(LOCAL), expected_overlaps);
    }

    drop(held);
    assert_clean(&cap);
}

#[test]
fn handover_allows_anonymous_to_authenticated_upgrade_and_blocks_subsequent_downgrade() {
    let base = Fixture::new().bytes("registerInitB64");
    let (share_a, reg_a) = registration_variant(&base, 1);

    for (replacement_source, original_closes_first) in
        [(LOCAL, true), (LOCAL, false), (OTHER, true), (OTHER, false)]
    {
        let cap = capacity_with_public_limit(ConnectionLimits::default(), 2);
        let original = open(
            &cap,
            LOCAL,
            share_a,
            1,
            AdmissionPriority::Anonymous,
            fresh(&reg_a),
        )
        .unwrap();
        let upgraded = open(
            &cap,
            replacement_source,
            share_a,
            2,
            AdmissionPriority::Authenticated,
            resume(&reg_a),
        )
        .unwrap();
        assert_eq!(cap.snapshot().public.unwrap().senders, 1);
        assert_eq!(cap.state.lock().unwrap().senders.public_overlaps(), 1);
        let receiver = open(
            &cap,
            LOCAL,
            share_a,
            3,
            AdmissionPriority::Anonymous,
            RoleRequest::Receiver,
        )
        .unwrap();
        let (first, last) = if original_closes_first {
            (original, upgraded)
        } else {
            (upgraded, original)
        };
        drop(first);
        assert_eq!(cap.snapshot().public.unwrap().senders, 1);
        assert_eq!(cap.state.lock().unwrap().senders.public_overlaps(), 0);
        if original_closes_first {
            // Once the upgraded Authenticated survivor owns the lease, Anonymous cannot downgrade it.
            assert_eq!(
                open(
                    &cap,
                    replacement_source,
                    share_a,
                    4,
                    AdmissionPriority::Anonymous,
                    resume(&reg_a),
                )
                .err(),
                Some(Refusal::PublicCeiling)
            );
        }
        drop((last, receiver));
        assert_clean(&cap);
    }
}

#[test]
fn handover_allows_owner_upgrade_and_rejects_owner_downgrade_across_public_ceiling() {
    let base = Fixture::new().bytes("registerInitB64");
    let (share_a, reg_a) = registration_variant(&base, 1);
    let (share_b, reg_b) = registration_variant(&base, 2);

    for (replacement_source, original_closes_first) in
        [(LOCAL, true), (LOCAL, false), (OTHER, true), (OTHER, false)]
    {
        let cap = capacity_with_public_limit(
            ConnectionLimits {
                senders: 2,
                receivers: 2,
                senders_per_source: 1,
                receivers_per_source: 2,
                ..ConnectionLimits::default()
            },
            2,
        );
        let original = open(
            &cap,
            LOCAL,
            share_a,
            10,
            AdmissionPriority::Anonymous,
            fresh(&reg_a),
        )
        .unwrap();
        let owner_b = open(
            &cap,
            THIRD,
            share_b,
            11,
            AdmissionPriority::Owner,
            fresh(&reg_b),
        )
        .unwrap();
        // Owner -> non-Owner downgrade cannot bypass saturated PublicCeiling (1 / 1).
        for downgrade in [
            AdmissionPriority::Anonymous,
            AdmissionPriority::Authenticated,
        ] {
            assert_eq!(
                open(&cap, THIRD, share_b, 12, downgrade, resume(&reg_b)).err(),
                Some(Refusal::PublicCeiling)
            );
        }
        // Anonymous -> Owner upgrade succeeds with zero public_overlaps (only `original` is public).
        let promoted = cap
            .accept(
                replacement_source,
                share_a,
                connection(13),
                UnixMillis(0),
                AdmissionPriority::Authenticated,
            )
            .unwrap();
        promoted
            .promote_role(resume(&reg_a), AdmissionPriority::Owner)
            .unwrap();
        assert_eq!(cap.snapshot().senders.in_use, 2);
        assert_eq!(cap.snapshot().public.unwrap().senders, 1);
        assert_eq!(cap.state.lock().unwrap().senders.overlaps(), 1);
        assert_eq!(cap.state.lock().unwrap().senders.public_overlaps(), 0);
        let receiver = open(
            &cap,
            LOCAL,
            share_a,
            14,
            AdmissionPriority::Anonymous,
            RoleRequest::Receiver,
        )
        .unwrap();

        let (first, last) = if original_closes_first {
            (original, promoted)
        } else {
            (promoted, original)
        };
        drop(first);
        assert_eq!(cap.snapshot().senders.in_use, 2);
        assert_eq!(cap.state.lock().unwrap().senders.overlaps(), 0);
        assert_eq!(
            cap.snapshot().public.unwrap().senders,
            u64::from(!original_closes_first)
        );
        drop((last, owner_b, receiver));
        assert_clean(&cap);
    }
}

#[test]
fn cross_ip_handover_into_source_with_same_ip_overlaps_uses_formal_source_count() {
    let base = Fixture::new().bytes("registerInitB64");
    let cap = high_burst_capacity(ConnectionLimits {
        senders: 128,
        receivers: 16,
        controls: 16,
        senders_per_source: 128,
        receivers_per_source: 16,
        controls_per_source: 16,
    });
    let variants: Vec<_> = (1u16..=120)
        .map(|seed| registration_variant(&base, seed))
        .collect();
    let mut held = Vec::new();
    // 96 Anonymous formal senders + 12 same-IP Anonymous overlaps on LOCAL.
    for (i, &(share, reg)) in variants[..96].iter().enumerate() {
        held.push(
            open(
                &cap,
                LOCAL,
                share,
                i as u64 + 1,
                AdmissionPriority::Anonymous,
                fresh(&reg),
            )
            .unwrap(),
        );
    }
    for (i, &(share, reg)) in variants[..12].iter().enumerate() {
        held.push(
            open(
                &cap,
                LOCAL,
                share,
                200 + i as u64,
                AdmissionPriority::Anonymous,
                resume(&reg),
            )
            .unwrap(),
        );
    }
    // Fill Authenticated global ceiling (112) via OTHER; one Authenticated sender on OTHER
    // then roams onto LOCAL via RESUME while LOCAL has 96 formal + 12 same-IP overlaps.
    for (i, &(share, reg)) in variants[96..112].iter().enumerate() {
        held.push(
            open(
                &cap,
                OTHER,
                share,
                400 + i as u64,
                AdmissionPriority::Authenticated,
                fresh(&reg),
            )
            .unwrap(),
        );
    }
    let (roam_share, roam_reg) = variants[96];
    let roamed = open(
        &cap,
        LOCAL,
        roam_share,
        500,
        AdmissionPriority::Authenticated,
        resume(&roam_reg),
    )
    .unwrap();
    {
        let state = cap.state.lock().unwrap();
        assert_eq!(state.total.senders, 112);
        assert_eq!(state.sources[&LOCAL].senders, 97);
        assert_eq!(state.senders.overlaps(), 13);
        assert_eq!(state.senders.source_overlaps(LOCAL), 13);
    }
    drop((roamed, held));
    assert_clean(&cap);
}
