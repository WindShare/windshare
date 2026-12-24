use super::*;
use std::net::{IpAddr, Ipv4Addr};

const OTHER: IpAddr = IpAddr::V4(Ipv4Addr::new(192, 0, 2, 5));

#[test]
fn both_resident_views_prefer_committed_shares_between_pending_leases() {
    let service = Service::default();
    let _leases =
        [1, 3, 4, 6, 7].map(|id| service.restore(share(id), Attribution::Anonymous).unwrap());
    let issuer = [1; 32];
    let committed = [2, 3, 5, 6].map(|id| {
        (
            share(id),
            Attribution::Account {
                issuer,
                account: [id; 16],
                credential: [id; 16],
            },
        )
    });
    let mut tiers = BTreeMap::new();
    let local = service.resident_load(BTreeMap::from(committed), |id, tier| {
        assert_eq!(tiers.insert(id, tier), None);
    });
    let status = service.resident_snapshot(issuer, BTreeMap::from(committed));
    assert_eq!(local.account, 4);
    assert_eq!(local.anonymous, 3);
    assert_eq!(tiers.len(), local.total());
    for id in [2, 3, 5, 6] {
        assert_eq!(tiers[&share(id)], CapacityTier::Standard);
    }
    for id in [1, 4, 7] {
        assert_eq!(tiers[&share(id)], CapacityTier::Anonymous);
    }
    assert_eq!(local.total() as u64, status.resident_shares);
    assert_eq!(status.resident_accounts.len(), 4);
}

fn assert_source_limit(result: Result<Residency, Refusal>) {
    let refusal = result.err().expect("source at capacity");
    assert_eq!(refusal.reason, RefusalReason::AnonymousSourceShareLimit);
    assert!(matches!(
        refusal.decision,
        RegistrationDecision::Unavailable(_)
    ));
}

#[test]
fn anonymous_charges_follow_the_original_source_and_exempt_accounts() {
    let (service, ticket, _, _, mut policy) = identity();
    policy.anonymous = true;
    // Five public slots give each source two slots after rounding up.
    policy.max_resident_shares = policy.owner_reserved_shares + 5;
    service.configure(policy).unwrap();
    let register = |id, ip| service.reserve(share(id), Attribution::Anonymous, ip);
    let first = register(1, LOCAL_SOURCE).unwrap();
    let overlap = register(1, OTHER).unwrap();
    overlap.sender_registered(OTHER);
    let _second = register(2, LOCAL_SOURCE).unwrap();
    drop(first);
    assert_source_limit(register(3, "::ffff:127.0.0.1".parse().unwrap()));

    let _ticket = service
        .reserve(share(3), ticket.attribution(), LOCAL_SOURCE)
        .unwrap();
    let _other = register(4, OTHER).unwrap();
    let _also_other = register(5, OTHER).unwrap();
    drop(overlap);
    let _replacement = register(6, LOCAL_SOURCE).unwrap();
}

#[test]
fn ipv6_source_is_one_prefix_and_reloads_only_restrict_new_shares() {
    let service = Service::default();
    let register =
        |id, ip: &str| service.reserve(share(id), Attribution::Anonymous, ip.parse().unwrap());
    let _first = register(1, "2001:db8:1:2::1").unwrap();
    let _second = register(2, "2001:db8:1:2::2").unwrap();
    // Nine public slots leave eight for anonymous admission after the standard reserve.
    service
        .configure(Policy {
            max_resident_shares: 9,
            owner_reserved_shares: 0,
            ..Policy::default()
        })
        .unwrap();
    assert_source_limit(register(3, "2001:db8:1:2::3"));
    let _overlap = register(1, "2001:db8:1:2::4").unwrap();
    let _other = register(3, "2001:db8:1:3::1").unwrap();
}

#[test]
fn recovered_sender_can_resume_at_capacity_without_reassigning_other_leases() {
    let service = Service::default();
    service
        .configure(Policy {
            max_resident_shares: 4,
            owner_reserved_shares: 0,
            ..Policy::default()
        })
        .unwrap();
    let register = |id, ip| service.reserve(share(id), Attribution::Anonymous, ip);
    let original = register(1, LOCAL_SOURCE).unwrap();
    let overlap = service.restore(share(1), Attribution::Anonymous).unwrap();
    overlap.sender_registered(OTHER);
    drop(original);
    assert_source_limit(register(2, LOCAL_SOURCE));

    let restored = service.restore(share(2), Attribution::Anonymous).unwrap();
    restored.sender_registered(LOCAL_SOURCE);
    drop(overlap);
    assert_source_limit(register(3, LOCAL_SOURCE));
    let _separate = register(3, OTHER).unwrap();
    drop(restored);
    let _available = register(4, LOCAL_SOURCE).unwrap();
}
