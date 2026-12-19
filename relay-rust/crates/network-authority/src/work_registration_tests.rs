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
fn issuance_budgets_only_charge_new_challenges() {
    let mut authority = work_authority(1, 2);
    let first = work_challenge(&mut authority, "shared", 1);
    for secret in 2..=4 {
        work_challenge(&mut authority, "shared", secret);
    }
    assert!(matches!(
        registration_fault(&mut authority, "shared", registration(5)),
        Fault::RateLimited { retry_after: 60 }
    ));
    for secret in 5..=8 {
        work_challenge(&mut authority, "other", secret);
    }
    let writes = authority.store.put_count;
    assert!(matches!(
        registration_fault(&mut authority, "third", registration(9)),
        Fault::RateLimited { retry_after: 30 }
    ));
    assert_eq!(authority.store.put_count, writes);
    assert_eq!(first.id, work_challenge(&mut authority, "shared", 1).id);
    assert_eq!(authority.store.put_count, writes);
    authority.register("shared", solved(1, first)).unwrap();

    authority.environment.now += 30;
    work_challenge(&mut authority, "third", 9);
}

#[test]
fn issuing_work_reclaims_expired_challenges_without_evicting_live_attempts() {
    let mut authority = work_authority(3, 10);
    let expired = work_challenge(&mut authority, "shared", 1);
    authority.environment.now += 1;
    let live = work_challenge(&mut authority, "shared", 2);
    authority.environment.now = expired.expires_at;
    work_challenge(&mut authority, "shared", 3);

    let prefix = format!("{}/", ProofKind::Work.registration_prefix());
    assert_eq!(authority.store.scan(&prefix, None).unwrap().len(), 2);
    assert_eq!(live.id, work_challenge(&mut authority, "shared", 2).id);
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
