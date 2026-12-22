use super::*;
use crate::{connection::CapacityTier, test_support::LOCAL_SOURCE};
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use ed25519_dalek::SigningKey;
use windshare_relay_access::{
    Credential, CredentialState, Digest,
    entitlement::{DAY_SECONDS, ENTITLEMENT_LIFETIME},
    ticket::Ticket,
    trust::Generation,
};
use windshare_relay_core::access::RegistrationDecision;

#[test]
fn newer_policy_revokes_forwarding_and_older_reports_cannot_restore_it() {
    let (service, ticket, _, generation, _) = identity();
    service.set_controller(Some(ticket.issuer));
    let policy = |version, admission| AuthorityState {
        generation,
        policy: Some(windshare_relay_access::usage::NodePolicy {
            version,
            admission,
            anonymous: true,
        }),
    };
    service
        .apply_authority(policy(1, Admission::Accepting))
        .unwrap();
    assert!(service.allowed(share(1), ticket.attribution()));
    assert!(service.anonymous());
    service
        .apply_authority(policy(2, Admission::Disabled))
        .unwrap();
    service
        .apply_authority(policy(1, Admission::Accepting))
        .unwrap();
    assert!(!service.public_enabled());
    assert!(!service.anonymous());
    assert!(!service.allowed(share(1), ticket.attribution()));
    assert!(!service.allowed(share(1), Attribution::Anonymous));
    service
        .apply_authority(policy(3, Admission::Accepting))
        .unwrap();
    assert!(service.allowed(share(1), ticket.attribution()));
}

#[path = "residency_tests.rs"]
mod residency;
#[path = "revocations_tests.rs"]
mod revocations;

const NOW: u64 = 20 * DAY_SECONDS + 120;

fn identity() -> (Service, Ticket, SigningKey, Generation, Policy) {
    let root = SigningKey::from_bytes(&[1; 32]);
    let key = SigningKey::from_bytes(&[2; 32]);
    let generation = Generation {
        issuer: root.verifying_key().to_bytes(),
        number: 1,
        key: key.verifying_key().to_bytes(),
        not_before: NOW - 100,
        expires_at: NOW + DAY_SECONDS,
    };
    let ticket = Ticket {
        issuer: generation.issuer,
        key_id: 1,
        account: [3; 16],
        credential: [4; 16],
        issued_at: NOW,
        expires_at: NOW + 3600,
        entitlement: Entitlement {
            version: 1,
            day: NOW / DAY_SECONDS,
            valid_until: NOW + ENTITLEMENT_LIFETIME,
            remaining_bytes: 1000,
            remaining_priority_seconds: 600,
        },
    };
    let policy = Policy {
        anonymous: false,
        shares_per_principal: 1,
        trusted_issuers: vec![TrustedIssuer {
            root: URL_SAFE_NO_PAD.encode(generation.issuer),
            certificate: URL_SAFE_NO_PAD.encode(generation.certify(&root).unwrap()),
        }],
        ..Policy::default()
    };
    let service = Service::default();
    service.configure(policy.clone()).unwrap();
    (service, ticket, key, generation, policy)
}

fn share(value: u8) -> ShareId {
    ShareId::new([value; 12]).unwrap()
}

#[test]
fn offline_tickets_share_a_resident_limit_and_reconnect_reuses_it() {
    let (service, ticket, key, generation, _) = identity();
    let token = Bearer::new(&URL_SAFE_NO_PAD.encode(ticket.issue(generation, &key).unwrap()));
    let Authorization::Granted {
        attribution,
        class,
        allowance,
    } = service.authorize(share(1), Some(&token), NOW)
    else {
        panic!("valid ticket refused");
    };
    assert_eq!(
        (class, allowance),
        (Class::Priority, Some(Allowance::Available))
    );
    let first = service
        .reserve(share(1), attribution, LOCAL_SOURCE)
        .unwrap();
    let resumed = service
        .reserve(share(1), attribution, LOCAL_SOURCE)
        .unwrap();
    let sibling = Ticket {
        credential: [5; 16],
        ..ticket
    }
    .attribution();
    assert!(matches!(
        service.reserve(share(2), sibling, LOCAL_SOURCE),
        Err(Refusal {
            decision: RegistrationDecision::Unavailable(_),
            reason: RefusalReason::PrincipalShareLimit,
        })
    ));
    drop(first);
    assert!(service.reserve(share(2), sibling, LOCAL_SOURCE).is_err());
    drop(resumed);
    assert!(service.reserve(share(2), sibling, LOCAL_SOURCE).is_ok());
}

#[test]
fn old_tickets_do_not_revive_allowance_or_revoked_credentials() {
    let (service, ticket, key, generation, _) = identity();
    let mut token = Bearer::new(&URL_SAFE_NO_PAD.encode(ticket.issue(generation, &key).unwrap()));
    let attribution = ticket.attribution();
    assert_eq!(
        service.control_tier(share(1), Some(&mut token), NOW),
        CapacityTier::Standard
    );
    assert_eq!(service.class(attribution, NOW).1, Some(Allowance::Stale));
    assert!(matches!(
        service.authorize(share(1), Some(&token), NOW),
        Authorization::Granted {
            class: Class::Priority,
            allowance: Some(Allowance::Available),
            ..
        }
    ));
    let spent = Entitlement {
        version: 2,
        valid_until: NOW + 1,
        remaining_bytes: 0,
        ..ticket.entitlement
    };
    assert!(service.refresh(ticket.issuer, ticket.account, spent, NOW));
    assert!(matches!(
        service.authorize(share(1), Some(&token), NOW),
        Authorization::Granted {
            class: Class::Lowest,
            allowance: Some(Allowance::Spent),
            ..
        }
    ));
    assert_eq!(
        service.class(attribution, NOW),
        (Class::Lowest, Some(Allowance::Spent))
    );
    service.expire_quotas(spent.valid_until);
    assert!(matches!(
        service.authorize(share(1), Some(&token), spent.valid_until),
        Authorization::Granted {
            class: Class::Lowest,
            allowance: Some(Allowance::Stale),
            ..
        }
    ));
    assert_eq!(
        service.class(attribution, spent.valid_until),
        (Class::Lowest, Some(Allowance::Stale))
    );
    service
        .apply_revocations(
            ticket.issuer,
            RevocationState {
                seq: 2,
                credentials: [(ticket.credential, NOW + 600)].into(),
            },
            |_| Ok(()),
        )
        .unwrap();
    assert!(!service.allowed(share(1), attribution));
    assert!(matches!(
        service.authorize(share(1), Some(&token), NOW),
        Authorization::Refused(Refusal {
            decision: RegistrationDecision::Denied,
            reason: RefusalReason::CredentialRevoked,
        })
    ));
    assert!(service.refresh(
        ticket.issuer,
        ticket.account,
        Entitlement {
            version: 3,
            ..ticket.entitlement
        },
        NOW,
    ));
    assert!(!service.allowed(share(1), attribution));
    assert_eq!(service.revocation_seq(ticket.issuer), 2);
}

#[test]
fn registration_retries_generation_mismatches_and_revalidates_cached_proof() {
    let (service, ticket, key, generation, _) = identity();
    let previous_token = URL_SAFE_NO_PAD.encode(ticket.issue(generation, &key).unwrap());
    let mut previous_bearer = Bearer::new(&previous_token);
    assert_eq!(
        service.control_tier(share(1), Some(&mut previous_bearer), NOW),
        CapacityTier::Standard
    );
    assert!(matches!(
        service.authorize(share(1), Some(&previous_bearer), ticket.expires_at),
        Authorization::Refused(Refusal {
            decision: RegistrationDecision::Denied,
            reason: RefusalReason::TicketExpired,
        })
    ));

    let next_key = SigningKey::from_bytes(&[8; 32]);
    let next_generation = Generation {
        number: generation.number + 1,
        key: next_key.verifying_key().to_bytes(),
        ..generation
    };
    let next_ticket = Ticket {
        key_id: next_generation.number,
        ..ticket
    };
    let next_token = URL_SAFE_NO_PAD.encode(next_ticket.issue(next_generation, &next_key).unwrap());
    let mut next_bearer = Bearer::new(&next_token);
    assert_eq!(
        service.control_tier(share(1), Some(&mut next_bearer), NOW),
        CapacityTier::Anonymous
    );
    assert!(matches!(
        service.authorize(share(1), Some(&next_bearer), NOW),
        Authorization::Refused(Refusal {
            decision: RegistrationDecision::Unavailable(_),
            reason: RefusalReason::TicketGenerationMismatch,
        })
    ));
    assert!(matches!(
        service.authorize(share(1), Some(&next_bearer), next_ticket.expires_at),
        Authorization::Refused(Refusal {
            decision: RegistrationDecision::Denied,
            reason: RefusalReason::TicketExpired,
        })
    ));

    let mut blocks = Blocks {
        version: 1,
        ..Blocks::default()
    };
    blocks.shares.insert(*share(2).as_bytes());
    assert!(service.apply_blocks(ticket.issuer, blocks));
    assert!(matches!(
        service.authorize(share(2), Some(&next_bearer), NOW),
        Authorization::Refused(Refusal {
            decision: RegistrationDecision::Denied,
            reason: RefusalReason::ShareBlocked,
        })
    ));

    service.apply_authority(next_generation.into()).unwrap();
    for stale_bearer in [previous_bearer, Bearer::new(&previous_token)] {
        assert!(matches!(
            service.authorize(share(1), Some(&stale_bearer), NOW + 1),
            Authorization::Refused(Refusal {
                decision: RegistrationDecision::Unavailable(_),
                reason: RefusalReason::TicketGenerationMismatch,
            })
        ));
    }
    assert!(matches!(
        service.authorize(share(1), Some(&next_bearer), NOW + 1),
        Authorization::Granted {
            attribution,
            class: Class::Priority,
            allowance: Some(Allowance::Available),
        } if attribution == ticket.attribution()
    ));

    service.set_controller(Some(ticket.issuer));
    service
        .apply_authority(AuthorityState {
            generation: next_generation,
            policy: Some(windshare_relay_access::usage::NodePolicy {
                version: 1,
                admission: windshare_relay_access::usage::Admission::Disabled,
                anonymous: false,
            }),
        })
        .unwrap();
    assert!(matches!(
        service.authorize(share(1), Some(&Bearer::new(&previous_token)), NOW + 1),
        Authorization::Refused(Refusal {
            decision: RegistrationDecision::Denied,
            reason: RefusalReason::NodePublicDisabled,
        })
    ));
}

#[test]
fn removing_an_issuer_disables_new_admission_and_preserves_generation_high_water() {
    let (service, ticket, key, generation, mut policy) = identity();
    let mut token = Bearer::new(&URL_SAFE_NO_PAD.encode(ticket.issue(generation, &key).unwrap()));
    assert_eq!(
        service.control_tier(share(1), Some(&mut token), NOW),
        CapacityTier::Standard
    );
    service
        .apply_authority(
            Generation {
                number: generation.number + 1,
                ..generation
            }
            .into(),
        )
        .unwrap();
    policy.trusted_issuers.clear();
    service.configure(policy).unwrap();
    assert!(matches!(
        service.authorize(share(1), Some(&token), NOW),
        Authorization::Refused(Refusal {
            decision: RegistrationDecision::Denied,
            reason: RefusalReason::IssuerInactive,
        })
    ));
    assert!(matches!(
        service.authorize(share(1), None, NOW),
        Authorization::Refused(Refusal {
            decision: RegistrationDecision::Denied,
            reason: RefusalReason::AnonymousDisabled,
        })
    ));
    assert!(matches!(
        service.authorize(share(1), Some(&Bearer::new("invalid")), NOW),
        Authorization::Refused(Refusal {
            decision: RegistrationDecision::Denied,
            reason: RefusalReason::TicketEncoding,
        })
    ));
}

fn owner_key() -> Credential {
    Credential {
        source: windshare_relay_access::CredentialSource::Configuration,
        principal: [1; 16],
        id: [2; 16],
        name: "owner".into(),
        digest: Digest::of(b"owner-secret"),
        created_at: NOW,
        last_used_at: None,
        state: CredentialState::Active,
    }
}

fn guest_key() -> Credential {
    Credential {
        source: windshare_relay_access::CredentialSource::Configuration,
        principal: [3; 16],
        id: [4; 16],
        name: "guest".into(),
        digest: Digest::of(b"guest-secret"),
        created_at: NOW,
        last_used_at: None,
        state: CredentialState::Active,
    }
}

#[test]
fn owner_control_reserve_requires_an_active_owner_credential() {
    let (service, ticket, key, generation, mut policy) = identity();
    let owner = owner_key();
    let attribution = owner.active_attribution().unwrap();
    policy.owner_principals.push(owner.principal);
    policy.credentials = vec![owner, guest_key()];
    service.configure(policy.clone()).unwrap();
    let target = share(1);
    let resident = service.reserve(target, attribution, LOCAL_SOURCE).unwrap();
    let tier =
        |token: Option<&str>| service.control_tier(target, token.map(Bearer::new).as_mut(), NOW);
    let account = URL_SAFE_NO_PAD.encode(ticket.issue(generation, &key).unwrap());
    assert_eq!(tier(Some("owner-secret")), CapacityTier::Owner);
    for token in [
        None,
        Some("unknown"),
        Some("guest-secret"),
        Some(account.as_str()),
    ] {
        assert_eq!(tier(token), CapacityTier::Standard);
    }
    assert_eq!(resident.role_tier(), CapacityTier::Owner);
    policy.credentials[0].state = CredentialState::Revoked { at: NOW };
    service.configure(policy).unwrap();
    assert_eq!(tier(Some("owner-secret")), CapacityTier::Anonymous);
    assert_eq!(tier(None), CapacityTier::Anonymous);
}

#[test]
fn local_owner_capacity_is_preserved_when_public_residency_is_full() {
    let service = Service::default();
    let credential = owner_key();
    service
        .configure(Policy {
            owner_reserved_shares: crate::config::MAX_RESIDENT_SHARES - 1,
            owner_principals: vec![credential.principal],
            credentials: vec![credential],
            ..Policy::default()
        })
        .unwrap();
    let public = service
        .reserve(share(1), Attribution::Anonymous, LOCAL_SOURCE)
        .unwrap();
    assert!(matches!(
        service.reserve(share(2), Attribution::Anonymous, LOCAL_SOURCE),
        Err(Refusal {
            decision: RegistrationDecision::Unavailable(_),
            reason: RefusalReason::ResidentShareCapacity,
        })
    ));
    let mut token = Bearer::new("owner-secret");
    assert_eq!(
        service.control_tier(share(2), Some(&mut token), NOW),
        CapacityTier::Owner
    );
    assert_eq!(
        service.credential_by_id([2; 16]).unwrap().last_used_at,
        None
    );
    let Authorization::Granted {
        attribution: owner,
        class: Class::Owner,
        allowance: None,
    } = service.authorize(share(2), Some(&token), NOW)
    else {
        panic!("owner refused");
    };
    let _owner = service.reserve(share(2), owner, LOCAL_SOURCE).unwrap();
    assert_eq!(
        service.credential_by_id([2; 16]).unwrap().last_used_at,
        Some(NOW * 1000)
    );
    assert_eq!(service.class(owner, NOW).0, Class::Owner);
    drop(public);
    assert!(service.allowed(share(2), owner));
}

#[test]
fn owner_can_use_all_reserved_shares_beyond_per_principal_limit() {
    let service = Service::default();
    let owner_credential = owner_key();
    let guest_credential = guest_key();
    let default_policy = Policy::default();
    let owner_reserve = default_policy.owner_reserved_shares;
    let per_principal = default_policy.shares_per_principal;
    assert!(owner_reserve > per_principal);
    service
        .configure(Policy {
            owner_principals: vec![owner_credential.principal],
            credentials: vec![owner_credential, guest_credential],
            ..default_policy
        })
        .unwrap();

    let owner = Attribution::Credential {
        principal: [1; 16],
        credential: [2; 16],
    };
    let guest = Attribution::Credential {
        principal: [3; 16],
        credential: [4; 16],
    };
    let mut owner_shares = Vec::with_capacity(owner_reserve);
    for index in 1..=u8::try_from(owner_reserve).unwrap() {
        owner_shares.push(service.reserve(share(index), owner, LOCAL_SOURCE).unwrap());
    }
    let mut guest_shares = Vec::with_capacity(per_principal);
    for index in 1..=u8::try_from(per_principal).unwrap() {
        guest_shares.push(
            service
                .reserve(share(100 + index), guest, LOCAL_SOURCE)
                .unwrap(),
        );
    }
    assert!(matches!(
        service.reserve(share(200), guest, LOCAL_SOURCE),
        Err(Refusal {
            decision: RegistrationDecision::Unavailable(_),
            reason: RefusalReason::PrincipalShareLimit,
        })
    ));
    drop(guest_shares);
    drop(owner_shares);
}

#[test]
fn with_forwarding_allows_concurrent_readers_and_fences_revocation() {
    use std::sync::{
        Barrier,
        atomic::{AtomicBool, Ordering},
        mpsc,
    };

    let (service, ticket, _, _, _) = identity();
    let attribution = ticket.attribution();

    // Two share actors must enter `with_forwarding` in parallel; an exclusive lock would deadlock.
    let barrier = Arc::new(Barrier::new(2));
    let other_service = service.clone();
    let other_barrier = Arc::clone(&barrier);
    let peer = std::thread::spawn(move || {
        other_service
            .with_forwarding(share(2), attribution, || {
                other_barrier.wait();
                true
            })
            .unwrap()
    });
    assert!(
        service
            .with_forwarding(share(1), attribution, || {
                barrier.wait();
                true
            })
            .unwrap()
    );
    assert!(peer.join().unwrap());

    // A block write must wait for any in-flight forwarding closure to finish.
    let (entered_tx, entered_rx) = mpsc::channel();
    let (release_tx, release_rx) = mpsc::channel();
    let (revoker_started_tx, revoker_started_rx) = mpsc::channel();
    let restricted_finished = Arc::new(AtomicBool::new(false));

    let forward_service = service.clone();
    let forwarder = std::thread::spawn(move || {
        forward_service.with_forwarding(share(1), attribution, || {
            entered_tx.send(()).unwrap();
            release_rx.recv().unwrap();
            42
        })
    });
    entered_rx.recv().unwrap();

    let revoke_service = service.clone();
    let revoke_done = Arc::clone(&restricted_finished);
    let revoker = std::thread::spawn(move || {
        let mut blocks = Blocks {
            version: 1,
            ..Blocks::default()
        };
        blocks.shares.insert(*share(1).as_bytes());
        revoker_started_tx.send(()).unwrap();
        assert!(revoke_service.apply_blocks(ticket.issuer, blocks));
        revoke_done.store(true, Ordering::Release);
    });
    revoker_started_rx.recv().unwrap();

    // Release the in-flight forwarder and ensure revocation then rejects subsequent forwards.
    assert!(!restricted_finished.load(Ordering::Acquire));
    release_tx.send(()).unwrap();
    assert_eq!(forwarder.join().unwrap(), Some(42));
    revoker.join().unwrap();
    assert!(restricted_finished.load(Ordering::Acquire));
    assert!(
        service
            .with_forwarding(share(1), attribution, || unreachable!())
            .is_none()
    );
}

#[test]
fn expire_quotas_skips_write_lock_until_a_deadline_is_due() {
    let (service, ticket, _, _, _) = identity();
    let attribution = ticket.attribution();
    assert!(service.refresh(ticket.issuer, ticket.account, ticket.entitlement, NOW));
    // Establish the current day floor once; steady-state ticks within the same day need no writer.
    service.expire_quotas(NOW);
    assert_eq!(
        service.class(attribution, NOW).1,
        Some(Allowance::Available)
    );

    // Holding a shared read lock while another thread runs steady-state `expire_quotas`
    // proves it takes only a shared read lock and never blocks waiting for a writer.
    let guard = service.read();
    let peer = service.clone();
    std::thread::spawn(move || peer.expire_quotas(NOW + 1))
        .join()
        .unwrap();
    drop(guard);

    service.expire_quotas(ticket.entitlement.valid_until);
    assert_eq!(
        service.class(attribution, ticket.entitlement.valid_until).1,
        Some(Allowance::Stale)
    );
}

#[test]
fn self_hosted_contribution_opt_out_keeps_local_service_keys_and_rejects_public_callers() {
    let (service, ticket, key, generation, mut policy) = identity();
    let owner_key = Credential {
        source: windshare_relay_access::CredentialSource::Configuration,
        principal: [10; 16],
        id: [11; 16],
        name: "owner".into(),
        digest: Digest::of(b"owner-secret"),
        created_at: NOW,
        last_used_at: None,
        state: CredentialState::Active,
    };
    let service_key = Credential {
        source: windshare_relay_access::CredentialSource::Configuration,
        principal: [20; 16],
        id: [21; 16],
        name: "automation".into(),
        digest: Digest::of(b"service-secret"),
        created_at: NOW,
        last_used_at: None,
        state: CredentialState::Active,
    };
    policy.anonymous = true;
    policy.contributing = false;
    policy.owner_principals = vec![owner_key.principal];
    policy.credentials = vec![owner_key, service_key];
    service.configure(policy.clone()).unwrap();

    assert!(!service.public_enabled());
    assert!(!service.anonymous());

    let mut owner_bearer = Bearer::new("owner-secret");
    assert_eq!(
        service.control_tier(share(1), Some(&mut owner_bearer), NOW),
        CapacityTier::Owner
    );
    assert!(matches!(
        service.authorize(share(1), Some(&owner_bearer), NOW),
        Authorization::Granted {
            class: Class::Owner,
            allowance: None,
            ..
        }
    ));

    let mut service_bearer = Bearer::new("service-secret");
    assert_eq!(
        service.control_tier(share(2), Some(&mut service_bearer), NOW),
        CapacityTier::Standard
    );
    let Authorization::Granted {
        attribution: local_service,
        class: Class::Priority,
        allowance: None,
    } = service.authorize(share(2), Some(&service_bearer), NOW)
    else {
        panic!("local service key should stay authorized when contribution is disabled");
    };
    assert!(service.allowed(share(2), local_service));

    assert!(matches!(
        service.authorize(share(3), None, NOW),
        Authorization::Refused(Refusal {
            decision: RegistrationDecision::Denied,
            reason: RefusalReason::AnonymousDisabled,
        })
    ));
    assert!(!service.allowed(share(3), Attribution::Anonymous));

    let mut account_bearer =
        Bearer::new(&URL_SAFE_NO_PAD.encode(ticket.issue(generation, &key).unwrap()));
    assert_eq!(
        service.control_tier(share(4), Some(&mut account_bearer), NOW),
        CapacityTier::Anonymous
    );
    assert!(matches!(
        service.authorize(share(4), Some(&account_bearer), NOW),
        Authorization::Refused(Refusal {
            decision: RegistrationDecision::Denied,
            reason: RefusalReason::NodePublicDisabled,
        })
    ));
    assert!(!service.allowed(share(4), ticket.attribution()));

    let next_key = SigningKey::from_bytes(&[9; 32]);
    let next_generation = Generation {
        number: generation.number + 1,
        key: next_key.verifying_key().to_bytes(),
        ..generation
    };
    let ahead_ticket = Ticket {
        key_id: next_generation.number,
        ..ticket
    };
    let ahead_bearer = Bearer::new(
        &URL_SAFE_NO_PAD.encode(ahead_ticket.issue(next_generation, &next_key).unwrap()),
    );
    assert!(matches!(
        service.authorize(share(5), Some(&ahead_bearer), NOW),
        Authorization::Refused(Refusal {
            decision: RegistrationDecision::Denied,
            reason: RefusalReason::NodePublicDisabled,
        })
    ));

    policy.credentials[1].state = CredentialState::Revoked { at: NOW };
    service.configure(policy).unwrap();
    assert!(!service.allowed(share(2), local_service));
    assert!(matches!(
        service.authorize(share(2), Some(&service_bearer), NOW),
        Authorization::Refused(Refusal {
            decision: RegistrationDecision::Denied,
            reason: RefusalReason::CredentialInactive,
        })
    ));
}

#[test]
fn class_revision_tracks_quota_and_owner_policy_mutations() {
    let (service, ticket, key, generation, mut policy) = identity();
    let mut changes = service.changes();
    let mut rev = service.class_revision();

    let bearer = Bearer::new(&URL_SAFE_NO_PAD.encode(ticket.issue(generation, &key).unwrap()));
    assert!(matches!(
        service.authorize(share(1), Some(&bearer), NOW),
        Authorization::Granted {
            class: Class::Priority,
            ..
        }
    ));
    assert!(!changes.has_changed().unwrap());
    assert!(service.class_revision() > rev);
    rev = service.class_revision();

    // Replaying the same ticket does not advance quotas and must not bump `class_revision`.
    assert!(matches!(
        service.authorize(share(2), Some(&bearer), NOW),
        Authorization::Granted {
            class: Class::Priority,
            ..
        }
    ));
    assert!(!changes.has_changed().unwrap());
    assert_eq!(service.class_revision(), rev);

    // Blocks and non-owner policy changes wake share actors without invalidating classes.
    let mut blocks = Blocks {
        version: 1,
        ..Blocks::default()
    };
    blocks.shares.insert(*share(9).as_bytes());
    assert!(service.apply_blocks(ticket.issuer, blocks));
    assert!(changes.has_changed().unwrap());
    let _ = changes.borrow_and_update();
    assert_eq!(service.class_revision(), rev);

    policy.anonymous = true;
    service.configure(policy.clone()).unwrap();
    assert!(changes.has_changed().unwrap());
    let _ = changes.borrow_and_update();
    assert_eq!(service.class_revision(), rev);

    policy.owner_principals.push([7; 16]);
    service.configure(policy).unwrap();
    assert!(changes.has_changed().unwrap());
    let _ = changes.borrow_and_update();
    assert!(service.class_revision() > rev);
    rev = service.class_revision();

    // Advancing an account's per-account settled_epoch bumps class_revision even
    // when its persisted quota snapshot did not change (e.g. same-second quarantine).
    service
        .apply_access_update(
            AccessUpdate {
                authority: generation.into(),
                quotas: Vec::new(),
                quota_day_floor: ticket.entitlement.day,
            },
            SettledAccounts {
                epoch: 3,
                accounts: &[(ticket.account, ticket.entitlement.day)],
            },
            NOW,
        )
        .unwrap();
    assert!(service.class_revision() > rev);
    rev = service.class_revision();
    // Absent accounts or non-advancing epochs leave class_revision untouched.
    service
        .apply_access_update(
            AccessUpdate {
                authority: generation.into(),
                quotas: Vec::new(),
                quota_day_floor: ticket.entitlement.day,
            },
            SettledAccounts {
                epoch: 3,
                accounts: &[
                    (ticket.account, ticket.entitlement.day),
                    ([9; 16], ticket.entitlement.day),
                ],
            },
            NOW,
        )
        .unwrap();
    assert_eq!(service.class_revision(), rev);

    // Advancing `quota_day_floor` retires active quotas even with no new quota entries.
    service
        .apply_access_update(
            AccessUpdate {
                authority: generation.into(),
                quotas: Vec::new(),
                quota_day_floor: ticket.entitlement.day + 1,
            },
            SettledAccounts::default(),
            NOW,
        )
        .unwrap();
    assert!(service.class_revision() > rev);
    assert_eq!(
        service.class(ticket.attribution(), NOW),
        (Class::Lowest, Some(Allowance::Stale))
    );
}

#[test]
fn reported_status_unifies_durable_and_live_residents_with_batch_cap() {
    use windshare_relay_access::usage::{Admission, NodePolicy, STATUS_BATCH_ENTRIES};

    let (service, ticket, _key, generation, _policy) = identity();
    let issuer = generation.issuer;
    let foreign_issuer = [99; 32];
    service
        .apply_authority(AuthorityState {
            generation,
            policy: Some(NodePolicy {
                version: 7,
                admission: Admission::Accepting,
                anonymous: true,
            }),
        })
        .unwrap();

    let account = |id: u16| {
        let mut bytes = [0u8; 16];
        bytes[14..].copy_from_slice(&id.to_be_bytes());
        bytes
    };
    let share_from = |id: u16| {
        let mut bytes = [0u8; 12];
        bytes[10..].copy_from_slice(&id.to_be_bytes());
        ShareId::new(bytes).unwrap()
    };

    let live_only = service
        .restore(
            share_from(1),
            Attribution::Account {
                issuer,
                account: account(20),
                credential: [1; 16],
            },
        )
        .unwrap();
    let shared_attr = Attribution::Account {
        issuer,
        account: account(10),
        credential: [2; 16],
    };
    let overlap = service.restore(share_from(2), shared_attr).unwrap();

    let durable = BTreeMap::from([
        (share_from(2), shared_attr),
        (
            share_from(3),
            Attribution::Account {
                issuer,
                account: account(5),
                credential: [3; 16],
            },
        ),
        (
            share_from(4),
            Attribution::Account {
                issuer,
                account: account(5),
                credential: [4; 16],
            },
        ),
        (
            share_from(5),
            Attribution::Account {
                issuer: foreign_issuer,
                account: account(1),
                credential: [5; 16],
            },
        ),
        (share_from(6), Attribution::Anonymous),
        (
            share_from(7),
            Attribution::Credential {
                principal: [7; 16],
                credential: [7; 16],
            },
        ),
        (
            share_from(8),
            Attribution::Account {
                issuer,
                account: [0; 16],
                credential: [8; 16],
            },
        ),
    ]);

    let status = service.reported_status(issuer, durable);
    assert_eq!(status.applied_policy_version, 7);
    assert_eq!(status.resident_shares, 8);
    assert_eq!(
        status.resident_accounts,
        vec![account(5), account(10), account(20)]
    );

    drop((live_only, overlap));

    let extra_live = service
        .restore(share_from(u16::MAX), ticket.attribution())
        .unwrap();
    let overflow_durable: BTreeMap<_, _> = (1..=u16::try_from(STATUS_BATCH_ENTRIES + 2).unwrap())
        .map(|i| {
            (
                share_from(i),
                Attribution::Account {
                    issuer,
                    account: account(i),
                    credential: [1; 16],
                },
            )
        })
        .collect();
    let mut capped = None;
    let events = crate::test_support::capture_events(|| {
        capped = Some(service.reported_status(issuer, overflow_durable));
    });
    let capped = capped.unwrap();
    assert_eq!(capped.resident_shares, (STATUS_BATCH_ENTRIES + 3) as u64);
    assert_eq!(capped.resident_accounts.len(), STATUS_BATCH_ENTRIES);
    assert!(
        capped
            .resident_accounts
            .windows(2)
            .all(|pair| pair[0] < pair[1])
    );
    assert!(
        events
            .iter()
            .any(|entry| entry["fields"]["event"] == "status_resident_accounts_truncated")
    );
    drop(extra_live);
}
