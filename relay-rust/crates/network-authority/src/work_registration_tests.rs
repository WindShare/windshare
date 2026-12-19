use super::*;
use sha2::{Digest, Sha256};

const SOURCE_REFILL_SECONDS: u64 = 240;
const GLOBAL_REFILL_SECONDS: u64 = 120;

fn work_authority(source_burst: u64, global_burst: u64) -> Authority<Memory, Clock> {
    let mut authority = fixture();
    let settings = Settings {
        registration: RegistrationPolicy::ProofOfWork,
        pow_bits: 4,
        source_rate: Rate {
            burst: source_burst,
            refill_seconds: SOURCE_REFILL_SECONDS,
        },
        global_rate: Rate {
            burst: global_burst,
            refill_seconds: GLOBAL_REFILL_SECONDS,
        },
        ..Settings::default()
    };
    save(&mut authority.store, "settings", &settings).unwrap();
    authority
}

fn registration_fault(
    authority: &mut Authority<Memory, Clock>,
    source: &str,
    request: Registration,
) -> Fault {
    authority
        .register(source, request)
        .unwrap_err()
        .downcast::<Fault>()
        .unwrap()
}

fn work_challenge(authority: &mut Authority<Memory, Clock>, source: &str, secret: u8) -> Challenge {
    match registration_fault(authority, source, registration(secret)) {
        Fault::Verification { challenge } if challenge.mode == RegistrationMode::ProofOfWork => {
            challenge
        }
        other => panic!("expected a work challenge, got {other:?}"),
    }
}

fn solved(secret: u8, challenge: Challenge) -> Registration {
    let solution = (0..4096)
        .map(|nonce| nonce.to_string())
        .find(|nonce| {
            let hash = Sha256::new()
                .chain_update(challenge.id.as_bytes())
                .chain_update(nonce.as_bytes())
                .finalize();
            hash[0].leading_zeros() >= u32::from(challenge.bits)
        })
        .unwrap();
    Registration::Verify {
        client_secret: setup_secret(secret),
        challenge: challenge.id,
        solution,
    }
}

#[test]
fn work_can_finish_after_relaxation_but_cannot_replace_required_email() {
    for next in [RegistrationPolicy::Email, RegistrationPolicy::Automatic] {
        let mut authority = work_authority(2, 10);
        let answer = solved(1, work_challenge(&mut authority, "source", 1));
        let mut settings = authority.settings().unwrap();
        settings.registration = next;
        save(&mut authority.store, "settings", &settings).unwrap();
        if next == RegistrationPolicy::Email {
            assert!(
                matches!(registration_fault(&mut authority, "source", answer),
                Fault::Verification { challenge } if challenge.mode == RegistrationMode::Email && challenge.id.is_empty())
            );
            assert_eq!(authority.account_count().unwrap(), 0);
        } else {
            assert!(
                authority
                    .register("source", answer)
                    .unwrap()
                    .profile
                    .email
                    .is_none()
            );
        }
    }
}

#[test]
fn shared_source_registrations_keep_their_work_and_share_creation_credit() {
    let mut authority = work_authority(2, 10);
    let first = work_challenge(&mut authority, "shared", 1);
    let second = work_challenge(&mut authority, "shared", 2);
    let third = work_challenge(&mut authority, "shared", 3);
    assert_ne!(first.id, second.id);
    assert_eq!(first.id, work_challenge(&mut authority, "shared", 1).id);

    let first = authority.register("shared", solved(1, first)).unwrap();
    let second = authority.register("shared", solved(2, second)).unwrap();
    assert_ne!(first.account, second.account);
    assert!(matches!(
        registration_fault(&mut authority, "shared", solved(3, third)),
        Fault::RateLimited { .. }
    ));
    assert_eq!(authority.account_count().unwrap(), 2);
}

#[test]
fn source_issuance_refusals_do_not_spend_network_credit_or_write_to_storage() {
    let mut authority = work_authority(1, 2);
    let before = authority.store.records.clone();
    let writes = authority.store.put_count;
    let first = work_challenge(&mut authority, "shared", 1);
    for secret in 2..=4 {
        work_challenge(&mut authority, "shared", secret);
    }
    assert!(matches!(
        registration_fault(&mut authority, "shared", registration(5)),
        Fault::RateLimited { retry_after: 60 }
    ));
    // Outstanding work can exceed the global creation burst without spending it.
    for secret in 5..=8 {
        work_challenge(&mut authority, "other", secret);
    }
    // All eight offers were issued despite the earlier source refusal.
    assert!(matches!(
        registration_fault(&mut authority, "third", registration(9)),
        Fault::RateLimited { retry_after: 30 }
    ));
    authority.environment.now += 29;
    assert!(matches!(
        registration_fault(&mut authority, "third", registration(9)),
        Fault::RateLimited { retry_after: 1 }
    ));
    authority.environment.now += 1;
    let third = work_challenge(&mut authority, "third", 9);
    authority.environment.now += 29;
    assert_eq!(first.id, work_challenge(&mut authority, "shared", 1).id);
    assert!(matches!(
        registration_fault(&mut authority, "shared", registration(10)),
        Fault::RateLimited { retry_after: 1 }
    ));
    authority.environment.now += 1;
    work_challenge(&mut authority, "shared", 10);
    assert_eq!(authority.store.put_count, writes);
    assert_eq!(authority.store.records, before);

    authority.register("shared", solved(1, first)).unwrap();
    let writes = authority.store.put_count;
    assert!(matches!(
        registration_fault(&mut authority, "shared", registration(10)),
        Fault::RateLimited {
            retry_after: SOURCE_REFILL_SECONDS
        }
    ));
    assert_eq!(authority.store.put_count, writes);
    // Completed work never needs another issuance token.
    authority.register("third", solved(9, third)).unwrap();
    assert!(matches!(
        registration_fault(&mut authority, "other", registration(5)),
        Fault::RateLimited {
            retry_after: GLOBAL_REFILL_SECONDS
        }
    ));
}

#[test]
fn network_backpressure_precedes_work_and_spares_retries_and_redemption() {
    let mut authority = work_authority(1, 1);
    let first = work_challenge(&mut authority, "shared", 1);
    let writes = authority.store.put_count;
    for secret in 2..=4 {
        work_challenge(&mut authority, "shared", secret);
    }
    // The slower source refill wins when both limits apply.
    assert!(matches!(
        registration_fault(&mut authority, "shared", registration(5)),
        Fault::RateLimited { retry_after: 60 }
    ));
    for secret in 5..=9 {
        assert!(matches!(
            registration_fault(&mut authority, "other", registration(secret)),
            Fault::RateLimited { retry_after: 30 }
        ));
    }
    assert_eq!(first.id, work_challenge(&mut authority, "other", 1).id);
    assert_eq!(authority.store.put_count, writes);
    authority.register("other", solved(1, first)).unwrap();
    assert_eq!(authority.account_count().unwrap(), 1);
}

#[test]
fn passive_discovery_leaves_room_for_registration_without_granting_an_extra_slot() {
    const HOURLY_REFILL_SECONDS: u64 = 60 * 60;
    let mut authority = work_authority(1, 1);
    let mut settings = authority.settings().unwrap();
    settings.global_rate.refill_seconds = HOURLY_REFILL_SECONDS;
    save(&mut authority.store, "settings", &settings).unwrap();

    let passive = work_challenge(&mut authority, "passive", 1);
    let active = work_challenge(&mut authority, "active", 2);
    assert!(matches!(
        registration_fault(&mut authority, "third", registration(3)),
        Fault::RateLimited {
            retry_after: challenges::CHALLENGE_SECONDS
        }
    ));
    assert_eq!(authority.account_count().unwrap(), 0);

    authority.register("active", solved(2, active)).unwrap();
    assert!(matches!(
        registration_fault(&mut authority, "passive", solved(1, passive)),
        Fault::RateLimited {
            retry_after: HOURLY_REFILL_SECONDS
        }
    ));
    assert_eq!(authority.account_count().unwrap(), 1);
}

#[test]
fn network_offer_burst_excludes_refills_at_expiry() {
    let mut authority = work_authority(2, 3);
    let mut settings = authority.settings().unwrap();
    settings.global_rate.refill_seconds = challenges::CHALLENGE_SECONDS;
    settings.registration = RegistrationPolicy::Automatic;
    save(&mut authority.store, "settings", &settings).unwrap();
    authority.register("first", registration(1)).unwrap();

    // Two slots remain. The next one arrives exactly when the offers expire.
    settings.registration = RegistrationPolicy::ProofOfWork;
    save(&mut authority.store, "settings", &settings).unwrap();
    let first = work_challenge(&mut authority, "second", 2);
    work_challenge(&mut authority, "third", 3);
    assert!(matches!(
        registration_fault(&mut authority, "fourth", registration(4)),
        Fault::RateLimited { retry_after: 225 }
    ));
    authority.register("second", solved(2, first)).unwrap();
}

#[test]
fn completed_work_survives_cold_start_and_network_change_and_redeems_once() {
    let mut authority = work_authority(1, 1);
    let first = work_challenge(&mut authority, "wifi", 1);
    assert_eq!(URL_SAFE_NO_PAD.decode(&first.id).unwrap().len(), 32);
    let answer = solved(1, first);
    authority.environment.work_issuance = WorkIssuance::default();
    authority.environment.now += 1;
    let replacement = work_challenge(&mut authority, "mobile", 1);
    assert!(
        matches!(&answer, Registration::Verify { challenge, .. } if *challenge != replacement.id)
    );
    let created = authority.register("mobile", answer.clone()).unwrap();
    let retried = authority.register("wifi", answer).unwrap();
    assert_eq!(created.credential, retried.credential);
    assert_eq!(authority.account_count().unwrap(), 1);
}

#[test]
fn difficulty_changes_apply_to_new_offers_and_honor_outstanding_work() {
    for next_bits in [3, 5] {
        let mut authority = work_authority(1, 1);
        let original = work_challenge(&mut authority, "wifi", 1);
        let answer = solved(1, original.clone());
        let mut settings = authority.settings().unwrap();
        settings.pow_bits = next_bits;
        save(&mut authority.store, "settings", &settings).unwrap();

        let replacement = work_challenge(&mut authority, "mobile", 1);
        assert_eq!(replacement.bits, next_bits);
        assert_ne!(replacement.id, original.id);
        authority.environment.work_issuance = WorkIssuance::default();
        authority.environment.now = original.expires_at - 1;
        authority.register("mobile", answer).unwrap();
        assert_eq!(authority.account_count().unwrap(), 1);
    }
}

#[test]
fn switching_to_email_still_requires_a_mailbox_for_outstanding_work() {
    let mut authority = work_authority(1, 1);
    let first = work_challenge(&mut authority, "wifi", 1);
    let mut settings = authority.settings().unwrap();
    settings.registration = RegistrationPolicy::Email;
    save(&mut authority.store, "settings", &settings).unwrap();
    assert!(matches!(
        registration_fault(&mut authority, "wifi", solved(1, first)),
        Fault::Verification { challenge } if challenge.mode == RegistrationMode::Email
    ));
    assert_eq!(authority.account_count().unwrap(), 0);
}

#[test]
fn work_is_bound_to_the_attempt_difficulty_and_authenticated_expiry() {
    let mut authority = work_authority(3, 10);
    let first = work_challenge(&mut authority, "shared", 1);
    let expired_at = first.expires_at;
    let answer = solved(1, first.clone());
    let wrong_attempt = solved(2, first.clone());
    authority.environment.now += 1;
    let mut altered_expiry = first.clone();
    let mut bytes = URL_SAFE_NO_PAD.decode(&first.id).unwrap();
    bytes[size_of::<u64>() - 1] ^= 1;
    altered_expiry.id = URL_SAFE_NO_PAD.encode(bytes);

    let mut altered_difficulty = first;
    let mut bytes = URL_SAFE_NO_PAD.decode(&altered_difficulty.id).unwrap();
    altered_difficulty.bits += 1;
    bytes[0] = altered_difficulty.bits;
    altered_difficulty.id = URL_SAFE_NO_PAD.encode(bytes);
    let invalid = [
        wrong_attempt,
        solved(1, altered_expiry),
        solved(1, altered_difficulty),
        Registration::Verify {
            client_secret: setup_secret(1),
            challenge: "invalid".into(),
            solution: "incorrect".into(),
        },
    ];
    let writes = authority.store.put_count;
    for request in invalid {
        assert!(matches!(
            registration_fault(&mut authority, "shared", request),
            Fault::Verification { challenge } if challenge.mode == RegistrationMode::ProofOfWork
        ));
    }
    assert_eq!(authority.store.put_count, writes);
    authority.environment.now = expired_at;
    assert!(matches!(
        registration_fault(&mut authority, "shared", answer),
        Fault::Verification { challenge } if challenge.expires_at > expired_at
    ));
    assert_eq!(authority.account_count().unwrap(), 0);
}

#[test]
fn rejected_work_keeps_the_live_challenge_without_writing_attempts() {
    let mut authority = fixture();
    let settings = Settings {
        registration: RegistrationPolicy::ProofOfWork,
        ..Settings::default()
    };
    save(&mut authority.store, "settings", &settings).unwrap();
    let first = work_challenge(&mut authority, "wifi", 1);
    let writes = authority.store.put_count;
    let mut request = registration(1);
    request.answer(first.id.clone(), "incorrect".to_owned());
    assert!(matches!(
        registration_fault(&mut authority, "wifi", request.clone()),
        Fault::Verification { challenge } if challenge.id == first.id
    ));
    request.change_solution("x".repeat(129));
    assert!(matches!(
        registration_fault(&mut authority, "wifi", request),
        Fault::Invalid
    ));
    assert_eq!(authority.store.put_count, writes);
}

#[test]
fn work_accepts_only_retained_peppers() {
    let mut authority = work_authority(2, 2);
    let first = work_challenge(&mut authority, "wifi", 1);
    let second = work_challenge(&mut authority, "wifi", 2);
    let next = format!("v2:{}", URL_SAFE_NO_PAD.encode([0x7a; 32]));
    authority.environment.peppers =
        PepperRing::parse(&format!("{next},v1:{}", URL_SAFE_NO_PAD.encode([0x5a; 32]))).unwrap();
    authority.register("wifi", solved(1, first)).unwrap();
    authority.environment.peppers = PepperRing::parse(&next).unwrap();
    assert!(matches!(
        registration_fault(&mut authority, "wifi", solved(2, second)),
        Fault::Verification { challenge } if challenge.mode == RegistrationMode::ProofOfWork
    ));
}

#[test]
fn creation_refill_is_independent_of_unrelated_cleanup() {
    for prune in [false, true] {
        let mut authority = fixture();
        let settings = Settings {
            source_rate: Rate {
                burst: 1,
                refill_seconds: 60,
            },
            ..Settings::default()
        };
        save(&mut authority.store, "settings", &settings).unwrap();
        authority.register("shared", registration(1)).unwrap();
        // Full recovery must also clear the two refusals that would otherwise trigger PoW.
        for _ in 0..2 {
            assert!(matches!(
                registration_fault(&mut authority, "shared", registration(2)),
                Fault::RateLimited { .. }
            ));
        }

        authority.environment.now += 60;
        if prune {
            authority.throttle("other", "probe", 10, 60).unwrap();
        }
        authority.environment.now += 59;
        authority.register("shared", registration(2)).unwrap();
        authority.environment.now += 1;
        assert!(matches!(
            registration_fault(&mut authority, "shared", registration(3)),
            Fault::RateLimited { retry_after: 59 }
        ));
    }
}

#[test]
fn creation_refill_respects_stored_expiry_and_current_rate() {
    // Slowing down cannot revive a reclaimable row. Speeding up can fill it earlier.
    for (previous, current) in [(60, 600), (600, 60)] {
        let mut authority = fixture();
        let mut settings = Settings {
            source_rate: Rate {
                burst: 1,
                refill_seconds: previous,
            },
            ..Settings::default()
        };
        save(&mut authority.store, "settings", &settings).unwrap();
        authority.register("shared", registration(1)).unwrap();
        settings.source_rate.refill_seconds = current;
        save(&mut authority.store, "settings", &settings).unwrap();

        authority.environment.now += 119;
        authority.register("shared", registration(2)).unwrap();
        assert!(matches!(
            registration_fault(&mut authority, "shared", registration(3)),
            Fault::RateLimited { retry_after } if retry_after == current
        ));
    }
}

#[test]
fn partial_refill_preserves_progress_toward_the_next_credit() {
    let mut authority = fixture();
    let spend =
        |authority: &mut Authority<Memory, Clock>| authority.throttle("source", "test", 2, 60);
    spend(&mut authority).unwrap();
    spend(&mut authority).unwrap();
    authority.environment.now += 119;
    spend(&mut authority).unwrap();
    assert!(matches!(
        spend(&mut authority).unwrap_err().downcast_ref::<Fault>(),
        Some(Fault::RateLimited { retry_after: 1 })
    ));
    authority.environment.now += 1;
    spend(&mut authority).unwrap();
}

#[test]
fn rate_limit_buckets_prune_expired_records_on_subsequent_writes() {
    let mut authority = fixture();
    // Seed a legacy un-expiring throttle row (missing `expires_at`) plus live creation & source buckets.
    authority
        .store
        .put("throttle/legacy/stale", r#"{"credit":0,"updated":1}"#)
        .unwrap();
    authority.register("203.0.113.1", registration(1)).unwrap();
    authority.throttle("203.0.113.2", "probe", 10, 60).unwrap();
    assert!(
        authority
            .store
            .get("throttle/legacy/stale")
            .unwrap()
            .is_none()
    );
    assert_eq!(
        authority
            .store
            .scan("creation-source/", None)
            .unwrap()
            .len(),
        1
    );
    assert_eq!(
        authority.store.scan("throttle/probe/", None).unwrap().len(),
        1
    );

    // Advance past full refill of both buckets; the next admitted write reclaims the expired rows.
    authority.environment.now += 20 * 600 + 1;
    authority.throttle("203.0.113.3", "probe", 10, 60).unwrap();
    assert_eq!(
        authority
            .store
            .scan("creation-source/", None)
            .unwrap()
            .len(),
        0
    );
    assert_eq!(
        authority.store.scan("throttle/probe/", None).unwrap().len(),
        1
    );
}

#[test]
fn previously_solved_work_cannot_claim_a_setup_with_a_live_email() {
    let mut authority = work_authority(2, 10);
    let work = solved(1, work_challenge(&mut authority, "source", 1));
    let mut settings = authority.settings().unwrap();
    settings.registration = RegistrationPolicy::Email;
    save(&mut authority.store, "settings", &settings).unwrap();
    let (_, mail) = authority
        .prepare_email("source", registration_email(&work), "alice@qq.com", &[])
        .unwrap();
    settings.registration = RegistrationPolicy::Automatic;
    save(&mut authority.store, "settings", &settings).unwrap();
    assert!(matches!(
        registration_fault(&mut authority, "source", work.clone()),
        Fault::RegistrationSending
    ));
    let code = mail.code().to_owned();
    let delivery = mail
        .accepted(&mut authority.store, authority.environment.now())
        .unwrap();
    for policy in [
        RegistrationPolicy::ProofOfWork,
        RegistrationPolicy::Automatic,
    ] {
        settings.registration = policy;
        save(&mut authority.store, "settings", &settings).unwrap();
        assert!(
            matches!(registration_fault(&mut authority, "source", work.clone()),
            Fault::Verification {challenge} if challenge == delivery)
        );
        assert_eq!(authority.account_count().unwrap(), 0);
    }
    let mut answer = registration(1);
    answer.answer(delivery.id, code);
    assert_eq!(
        authority
            .register("source", answer)
            .unwrap()
            .profile
            .email
            .as_deref(),
        Some("alice@qq.com")
    );
}
