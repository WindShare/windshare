use super::grant::Grant;
use super::*;
use crate::entitlement::{Allowance, Class, DAY_SECONDS, ENTITLEMENT_LIFETIME, advance};
use crate::trust::{Error, MAX_CERTIFICATE_LIFETIME};

const NOW: u64 = 20 * DAY_SECONDS + 120;

fn fixture() -> (SigningKey, SigningKey, Generation, Ticket, TrustStore) {
    let root = SigningKey::from_bytes(&[11; 32]);
    let online = SigningKey::from_bytes(&[22; 32]);
    let generation = Generation {
        issuer: root.verifying_key().to_bytes(),
        number: 1,
        key: online.verifying_key().to_bytes(),
        not_before: NOW - 120,
        expires_at: NOW + DAY_SECONDS,
    };
    let ticket = Ticket {
        issuer: generation.issuer,
        key_id: 1,
        account: [1; 16],
        credential: [2; 16],
        issued_at: NOW,
        expires_at: NOW + TICKET_LIFETIME,
        grant: Entitlement {
            version: 1,
            day: NOW / DAY_SECONDS,
            valid_until: NOW + ENTITLEMENT_LIFETIME,
            remaining_bytes: 100,
            remaining_priority_seconds: 600,
        },
    };
    let certified =
        Generation::verify(&generation.certify(&root).unwrap(), generation.issuer).unwrap();
    let mut trust = TrustStore::default();
    trust.accept(certified, NOW).unwrap();
    (root, online, generation, ticket, trust)
}

#[test]
fn pairing_and_relay_tickets_are_not_interchangeable_even_with_the_same_signer() {
    let (_, key, generation, relay, trusted) = fixture();
    let pickup = PairingTicket::new(generation, relay.account, relay.credential, NOW, Pickup);
    let pairing = pickup.issue(generation, &key).unwrap();
    let account = relay.issue(generation, &key).unwrap();
    assert_eq!(PairingTicket::verify(&pairing, &trusted, NOW), Ok(pickup));
    assert!(Ticket::verify(&pairing, &trusted, NOW).is_err());
    assert!(PairingTicket::verify(&account, &trusted, NOW).is_err());
    let wrong_domain = trust::sign(Entitlement::DOMAIN, &pickup.encode(), &key);
    assert_eq!(
        PairingTicket::verify(&wrong_domain, &trusted, NOW),
        Err(VerificationError::Invalid(Error::Signature))
    );
    let mut wrong_audience = pickup.encode();
    *wrong_audience.last_mut().unwrap() ^= 1;
    let mut noncanonical = pickup.encode();
    noncanonical.splice(1..2, [24, 1]);
    for payload in [wrong_audience, noncanonical, relay.encode()] {
        let signed = trust::sign(Pickup::DOMAIN, &payload, &key);
        assert_eq!(
            PairingTicket::verify(&signed, &trusted, NOW),
            Err(VerificationError::Invalid(Error::Encoding))
        );
    }
}

#[test]
fn pairing_respects_the_certificate_window_and_persisted_generation() {
    let (root, key, generation, relay, mut trusted) = fixture();
    let pickup = PairingTicket::new(generation, relay.account, relay.credential, NOW, Pickup);
    let signed = pickup.issue(generation, &key).unwrap();
    assert_eq!(pickup.expires_at, NOW + TICKET_LIFETIME);
    assert_eq!(pickup.issue(generation, &root), Err(Error::Untrusted));
    let expired = Err(VerificationError::Invalid(Error::Expired));
    assert_eq!(
        PairingTicket::verify(&signed, &trusted, NOW - trust::CLOCK_SKEW - 1),
        expired
    );
    assert_eq!(
        PairingTicket::verify(&signed, &trusted, NOW - trust::CLOCK_SKEW),
        Ok(pickup)
    );
    assert_eq!(
        PairingTicket::verify(&signed, &trusted, pickup.expires_at),
        expired
    );
    for invalid in [
        PairingTicket {
            account: [0; 16],
            ..pickup
        },
        PairingTicket {
            credential: [0; 16],
            ..pickup
        },
        PairingTicket {
            expires_at: pickup.expires_at + 1,
            ..pickup
        },
        PairingTicket {
            expires_at: NOW,
            ..pickup
        },
    ] {
        assert_eq!(invalid.issue(generation, &key), Err(Error::Lifetime));
        let malformed = trust::sign(Pickup::DOMAIN, &invalid.encode(), &key);
        assert_eq!(
            PairingTicket::verify(&malformed, &trusted, NOW),
            Err(VerificationError::Invalid(Error::Lifetime))
        );
    }
    let next = Generation {
        number: 2,
        ..generation
    };
    trusted.accept(next, NOW).unwrap();
    assert_eq!(trusted.accept(generation, NOW), Err(Error::Rollback));
    assert_eq!(
        PairingTicket::verify(&signed, &trusted, NOW),
        Err(VerificationError::GenerationMismatch {
            issuer: generation.issuer,
            presented_generation: generation.number,
            installed_generation: next.number,
        })
    );
}

#[test]
fn identity_outlives_entitlement_without_replenishing_it() {
    let (_, key, generation, ticket, trust) = fixture();
    let signed = ticket.issue(generation, &key).unwrap();
    let verified = Ticket::verify(&signed, &trust, NOW + ENTITLEMENT_LIFETIME).unwrap();
    assert_eq!(verified.attribution(), ticket.attribution());
    assert_eq!(
        verified.grant.allowance(NOW + ENTITLEMENT_LIFETIME),
        Allowance::Stale
    );
    assert_eq!(Entitlement::class(Allowance::Stale), Class::Lowest);
    let spent = Entitlement {
        version: 2,
        remaining_bytes: 0,
        ..ticket.grant
    };
    let mut cached = Some(ticket.grant);
    assert!(!advance(&mut cached, ticket.grant));
    let renewed = Entitlement {
        valid_until: ticket.grant.valid_until + 60,
        ..ticket.grant
    };
    assert!(advance(&mut cached, renewed));
    assert_eq!(cached, Some(renewed));
    assert!(!advance(&mut cached, ticket.grant));
    assert!(advance(&mut cached, spent));
    assert!(!advance(&mut cached, renewed));
    assert!(!advance(&mut cached, verified.grant));
    assert_eq!(cached, Some(spent));
    let next_day = Entitlement {
        version: 1,
        day: spent.day + 1,
        valid_until: (spent.day + 1) * DAY_SECONDS + ENTITLEMENT_LIFETIME,
        remaining_bytes: 100,
        remaining_priority_seconds: 600,
    };
    assert!(advance(&mut cached, next_day));
    assert!(!advance(&mut cached, spent));
    assert_eq!(cached, Some(next_day));
    assert_eq!(spent.allowance(NOW), Allowance::Spent);
    assert_eq!(
        spent.allowance((spent.day + 1) * DAY_SECONDS),
        Allowance::Stale
    );
}

#[test]
fn signed_identity_rejects_corruption_wrong_issuer_expiry_and_wrong_audience() {
    let (_, key, generation, ticket, trust) = fixture();
    let mut signed = ticket.issue(generation, &key).unwrap();
    signed[20] ^= 1;
    assert!(Ticket::verify(&signed, &trust, NOW).is_err());
    let signed = ticket.issue(generation, &key).unwrap();
    assert_eq!(
        Ticket::verify(&signed, &TrustStore::default(), NOW),
        Err(VerificationError::Invalid(Error::Untrusted))
    );
    assert_eq!(
        Ticket::verify(&signed, &trust, ticket.expires_at),
        Err(VerificationError::Invalid(Error::Expired))
    );
    let mut payload = ticket.encode();
    let offset = payload
        .windows(Entitlement::AUDIENCE.len())
        .position(|bytes| bytes == Entitlement::AUDIENCE.as_bytes())
        .unwrap();
    payload[offset] = b'x';
    assert_eq!(
        Ticket::verify(
            &trust::sign(Entitlement::DOMAIN, &payload, &key),
            &trust,
            NOW
        ),
        Err(VerificationError::Invalid(Error::Encoding))
    );
}

#[test]
fn certified_generations_reject_rollback_equivocation_and_excess_lifetime() {
    let (root, key, generation, ticket, mut trust) = fixture();
    let second = Generation {
        number: 2,
        ..generation
    };
    trust
        .accept(
            Generation::verify(&second.certify(&root).unwrap(), second.issuer).unwrap(),
            NOW,
        )
        .unwrap();
    assert_eq!(trust.accept(generation, NOW), Err(Error::Rollback));
    assert_eq!(
        trust.accept(
            Generation {
                key: [3; 32],
                ..second
            },
            NOW
        ),
        Err(Error::Rollback)
    );
    assert_eq!(
        Ticket::verify(&ticket.issue(generation, &key).unwrap(), &trust, NOW),
        Err(VerificationError::GenerationMismatch {
            issuer: generation.issuer,
            presented_generation: generation.number,
            installed_generation: second.number,
        })
    );
    assert_eq!(
        Generation {
            expires_at: generation.not_before + MAX_CERTIFICATE_LIFETIME + 1,
            ..generation
        }
        .certify(&root),
        Err(Error::Lifetime)
    );
    let certificate = generation.certify(&root).unwrap();
    assert_eq!(
        Generation::verify(&certificate, key.verifying_key().to_bytes()),
        Err(Error::Signature)
    );
}

#[test]
fn attribution_separates_issuer_credential_and_principal() {
    let (_, _, _, ticket, _) = fixture();
    let first = ticket.attribution();
    let second = Ticket {
        credential: [3; 16],
        ..ticket
    }
    .attribution();
    let outsider = Ticket {
        issuer: [4; 32],
        ..ticket
    }
    .attribution();
    assert_eq!(first.principal([0; 12]), second.principal([0; 12]));
    assert_ne!(first.credential(), second.credential());
    assert_ne!(first.principal([0; 12]), outsider.principal([0; 12]));
    for attribution in [
        first,
        Attribution::Anonymous,
        Attribution::Credential {
            principal: [6; 16],
            credential: [7; 16],
        },
    ] {
        assert_eq!(Attribution::decode(attribution.encode()), Some(attribution));
    }
}

#[test]
fn ticket_rejects_noncanonical_encoding_and_unbounded_entitlements() {
    let (_, key, generation, ticket, trust) = fixture();
    let mut payload = ticket.encode();
    payload.splice(1..2, [24, 1]);
    assert_eq!(
        Ticket::verify(
            &trust::sign(Entitlement::DOMAIN, &payload, &key),
            &trust,
            NOW
        ),
        Err(VerificationError::Invalid(Error::Encoding))
    );
    let invalid = Ticket {
        grant: Entitlement {
            valid_until: NOW + ENTITLEMENT_LIFETIME + 1,
            ..ticket.grant
        },
        ..ticket
    };
    assert_eq!(invalid.issue(generation, &key), Err(Error::Lifetime));
}

#[test]
fn malformed_key_ids_are_invalid_even_for_a_different_generation() {
    let (_, key, _, ticket, trust) = fixture();
    for key_id in [0, u64::MAX] {
        let payload = Ticket { key_id, ..ticket }.encode();
        assert_eq!(
            Ticket::verify(
                &trust::sign(Entitlement::DOMAIN, &payload, &key),
                &trust,
                NOW
            ),
            Err(VerificationError::Invalid(Error::Lifetime))
        );
    }
}

#[test]
fn traffic_and_priority_balances_define_a_single_fresh_class() {
    let (_, _, _, ticket, _) = fixture();
    for (bytes, seconds, state, class) in [
        (1, DAY_SECONDS, Allowance::Available, Class::Priority),
        (1, 0, Allowance::PrioritySpent, Class::Standard),
        (0, 600, Allowance::Spent, Class::Lowest),
        (0, 0, Allowance::Spent, Class::Lowest),
    ] {
        let value = Entitlement {
            remaining_bytes: bytes,
            remaining_priority_seconds: seconds,
            ..ticket.grant
        };
        assert!(value.valid_snapshot(NOW));
        assert_eq!(
            (value.allowance(NOW), Entitlement::class(state)),
            (state, class)
        );
        assert_eq!(value.allowance(value.valid_until), Allowance::Stale);
    }
    assert!(
        !Entitlement {
            remaining_priority_seconds: DAY_SECONDS + 1,
            ..ticket.grant
        }
        .valid_snapshot(NOW)
    );
}
