use super::*;

#[test]
fn ticket_inventory_excludes_bound_devices_and_notifications_only_reach_affected_shares() {
    let (service, ticket, ..) = identity();
    let issuer = ticket.issuer;
    let local = Ticket {
        credential: [5; 16],
        ..ticket
    };
    service.apply_device(DeviceCredential {
        key: Credential {
            source: windshare_relay_access::CredentialSource::AccountDevice,
            principal: [1; 16],
            id: local.credential,
            name: "local".into(),
            digest: Digest::of(b"local"),
            created_at: NOW,
            last_used_at: None,
            state: CredentialState::Active,
        },
        account: Some(BoundAccount {
            issuer,
            account: ticket.account,
        }),
    });
    let _live = service.restore(share(1), ticket.attribution()).unwrap();
    let _bound = service.restore(share(2), local.attribution()).unwrap();
    let durable = [
        (share(3), ticket.attribution()),
        (
            share(4),
            Ticket {
                credential: [7; 16],
                ..ticket
            }
            .attribution(),
        ),
        (
            share(5),
            Ticket {
                credential: [0; 16],
                ..ticket
            }
            .attribution(),
        ),
        (
            share(6),
            Ticket {
                issuer: [99; 32],
                credential: [8; 16],
                ..ticket
            }
            .attribution(),
        ),
        (share(7), local.attribution()),
    ]
    .into();
    assert_eq!(
        service.resident_credentials(issuer, durable),
        [ticket.credential, [7; 16]].into()
    );
    let changes = service.changes();
    let apply = |issuer, seq, id| {
        service
            .apply_revocations(
                issuer,
                RevocationState {
                    seq,
                    credentials: [(id, NOW)].into(),
                },
                |_| Ok(()),
            )
            .unwrap()
    };
    assert!(!apply([9; 32], 1, ticket.credential));
    assert!(!apply(issuer, 1, [7; 16]));
    assert!(!apply(issuer, 2, local.credential));
    assert!(service.allowed(share(1), ticket.attribution()));
    assert!(service.allowed(share(2), local.attribution()));
    assert!(!changes.has_changed().unwrap());
    assert!(apply(issuer, 3, ticket.credential));
    assert!(changes.has_changed().unwrap());
    assert!(!service.allowed(share(1), ticket.attribution()));
    assert!(service.allowed(share(2), local.attribution()));
}

#[test]
fn pruning_rechecks_renewals_and_durable_or_live_references_before_deleting() {
    let (service, ticket, ..) = identity();
    let issuer = ticket.issuer;
    let id = ticket.credential;
    let apply = |seq, expiry| {
        service
            .apply_revocations(
                issuer,
                RevocationState {
                    seq,
                    credentials: [(id, expiry)].into(),
                },
                |_| Ok(()),
            )
            .unwrap();
    };
    apply(1, NOW);
    assert_eq!(
        service
            .expired_unprotected_revocations(NOW, BTreeMap::new())
            .0,
        [(issuer, id)]
    );
    apply(2, NOW + 10);
    service
        .prune_revocations(NOW, BTreeMap::new, |_| panic!("renewed"))
        .unwrap();
    let later = NOW + DAY_SECONDS;
    service
        .prune_revocations(
            later,
            || [(share(1), ticket.attribution())].into(),
            |_| panic!("pending recovery"),
        )
        .unwrap();
    let live = service.restore(share(1), ticket.attribution()).unwrap();
    service
        .prune_revocations(later, BTreeMap::new, |_| panic!("resident"))
        .unwrap();
    assert!(!service.allowed(share(1), ticket.attribution()));
    drop(live);
    assert!(
        service
            .prune_revocations(later, BTreeMap::new, |_| anyhow::bail!("busy"))
            .is_err()
    );
    assert!(!service.allowed(share(1), ticket.attribution()));
    service
        .prune_revocations(later, BTreeMap::new, |expired| {
            assert_eq!(expired, [(issuer, id)]);
            Ok(())
        })
        .unwrap();
    assert!(service.allowed(share(1), ticket.attribution()));
    assert_eq!(service.revocation_seq(issuer), 2);
}

#[test]
fn restore_access_merges_revocations_monotonically() {
    let (service, ticket, ..) = identity();
    let issuer = ticket.issuer;
    let id = ticket.credential;
    service
        .apply_revocations(
            issuer,
            RevocationState {
                seq: 5,
                credentials: [(id, NOW + 100)].into(),
            },
            |_| Ok(()),
        )
        .unwrap();
    service
        .restore_access(
            AccessSnapshot {
                authorities: vec![],
                blocks: vec![],
                revocations: [(
                    issuer,
                    RevocationState {
                        seq: 3,
                        credentials: [(id, NOW + 10), ([9; 16], NOW + 20)].into(),
                    },
                )]
                .into(),
                quotas: vec![],
                quota_day_floor: 0,
            },
            NOW,
        )
        .unwrap();
    assert_eq!(service.revocation_seq(issuer), 5);
    assert!(!service.has_expired_revocations(NOW + 15));
    assert!(service.has_expired_revocations(NOW + 20));
    assert!(!service.allowed(share(1), ticket.attribution()));
}
