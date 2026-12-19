use super::*;
use crate::governance::public_mail::save_failure;

fn setup() -> (Authority<Memory, Clock>, String) {
    let mut authority = fixture();
    let admin = authority
        .initialize("init", "init", "admin", "correct horse battery")
        .unwrap();
    save(&mut authority.store, "account-count", &4_000u64).unwrap();
    (authority, admin)
}

fn test_delivery(authority: &mut Authority<Memory, Clock>, admin: &str) -> (String, EmailDelivery) {
    authority
        .prepare_email(
            "admin",
            EmailVerification::PublicTest {
                session: admin.into(),
            },
            "operator@gmail.com",
            &[],
        )
        .unwrap()
}

fn test_code(authority: &mut Authority<Memory, Clock>, admin: &str) -> (String, Challenge, String) {
    let (address, delivery) = test_delivery(authority, admin);
    let code = delivery.code().to_owned();
    let challenge = delivery
        .accepted(&mut authority.store, authority.environment.now)
        .unwrap();
    (address, challenge, code)
}

fn record(
    authority: &mut Authority<Memory, Clock>,
    generation: u64,
    reason: MailFailureReason,
) -> Option<ConfigurationFault> {
    save_failure(
        &mut authority.store,
        TEST_SENDER,
        generation,
        MailFailure {
            at: authority.environment.now,
            reason,
        },
    )
    .unwrap()
}

#[test]
fn public_probes_share_the_custom_inbox_limit_but_verify_the_exact_destination() {
    let (mut authority, admin) = setup();
    let extra = Mailbox::parse_extra_domains("partner.edu");
    let inbox = "Operator@partner.edu";
    let probe = || EmailVerification::PublicTest {
        session: admin.clone(),
    };
    let mut destinations = std::collections::BTreeSet::new();
    for _ in 0..3 {
        let (address, delivery) = authority
            .prepare_email("office", probe(), inbox, &extra)
            .unwrap();
        assert_ne!(address, inbox);
        assert!(destinations.insert(address.clone()));
        let code = delivery.code().to_owned();
        let challenge = delivery
            .accepted(&mut authority.store, authority.environment.now)
            .unwrap();
        assert!(
            authority
                .confirm_public_mail(&admin, inbox, &challenge.id, &code)
                .is_err()
        );
        authority
            .confirm_public_mail(&admin, &address, &challenge.id, &code)
            .unwrap();
    }

    // A fresh source isolates the shared inbox budget from the source limit.
    for purpose in [probe(), registration_email(&registration(1))] {
        assert!(matches!(
            authority.prepare_email("home", purpose, "operator@partner.edu", &extra),
            Err(error) if matches!(error.downcast_ref::<Fault>(), Some(Fault::RateLimited { .. }))
        ));
    }
}

#[test]
fn global_refusal_preserves_the_policy_and_issued_codes_but_requires_a_fresh_public_test() {
    let (mut authority, admin) = setup();
    let (old_inbox, old_test, old_code) = test_code(&mut authority, &admin);
    let (_, in_flight) = test_delivery(&mut authority, &admin);
    let generation = in_flight.mail_generation;
    let mut issued = registration(1);
    let (challenge, code) = authority
        .deliver_email(
            "user",
            registration_email(&issued),
            &Mailbox::parse("user@qq.com").unwrap(),
        )
        .unwrap();
    issued.answer(challenge.id, code);

    let plan = MailFailureReason::Configuration(ConfigurationFault::Plan);
    assert_eq!(
        record(&mut authority, generation, plan),
        Some(ConfigurationFault::Plan)
    );
    assert_eq!(
        record(
            &mut authority,
            generation,
            MailFailureReason::AddressSuppressed
        ),
        None
    );
    let snapshot = authority.console(&admin).unwrap();
    assert_eq!(snapshot["registration_mode"], "email");
    assert_eq!(snapshot["mail"]["verified_at"], DAY_SECONDS);
    assert_eq!(snapshot["mail"]["delivery"]["reason"], "plan");
    assert_eq!(
        snapshot["last_mail_failure"]["reason"],
        "address_suppressed"
    );
    assert!(matches!(
        authority
            .register("next", registration(2))
            .unwrap_err()
            .downcast_ref(),
        Some(Fault::RegistrationUnavailable)
    ));
    assert!(
        matches!(authority.prepare_email("next", registration_email(&registration(2)), "next@qq.com", &[]),
        Err(error) if matches!(error.downcast_ref(), Some(Fault::RegistrationUnavailable)))
    );
    let session = authority.register("user", issued).unwrap();
    assert_eq!(session.profile.email.as_deref(), Some("user@qq.com"));

    let change = |registration| SettingsChanges {
        registration: Some(registration),
        ..Default::default()
    };
    authority
        .update_settings(&admin, &change(RegistrationPolicy::ProofOfWork))
        .unwrap();
    for mode in [
        RegistrationPolicy::ByAccountCount,
        RegistrationPolicy::Email,
    ] {
        assert!(matches!(
            authority
                .update_settings(&admin, &change(mode))
                .unwrap_err()
                .downcast_ref(),
            Some(Fault::PublicMailRequired)
        ));
    }
    assert!(
        authority
            .confirm_public_mail(&admin, &old_inbox, &old_test.id, &old_code)
            .is_err()
    );
    assert!(
        in_flight
            .accepted(&mut authority.store, authority.environment.now)
            .is_err()
    );
    let (inbox, challenge, code) = test_code(&mut authority, &admin);
    let pending = authority.active_sender().unwrap().generation;
    authority
        .confirm_public_mail(&admin, &inbox, &challenge.id, &code)
        .unwrap();
    // Even within one clock tick, a late failure cannot revoke a newer check.
    assert_eq!(record(&mut authority, pending, plan), None);
    let restored = authority
        .update_settings(&admin, &change(RegistrationPolicy::ByAccountCount))
        .unwrap();
    assert!(restored.mail.permits_registration());
    assert_eq!(restored.last_mail_failure.unwrap().reason, plan);
}

#[test]
fn reselecting_a_sender_keeps_its_history_but_not_its_qualification_or_old_test() {
    let (mut authority, admin) = setup();
    let (inbox, challenge, code) = test_code(&mut authority, &admin);
    authority.environment.mail_sender = Some("other@windshare.test");
    assert!(
        authority
            .confirm_public_mail(&admin, &inbox, &challenge.id, &code)
            .is_err()
    );
    authority.environment.mail_sender = Some(TEST_SENDER);
    assert!(
        authority
            .confirm_public_mail(&admin, &inbox, &challenge.id, &code)
            .is_err()
    );
    let snapshot = authority.console(&admin).unwrap();
    assert_eq!(snapshot["mail"]["verified_at"], DAY_SECONDS);
    assert_eq!(snapshot["mail"]["delivery"]["state"], "needs_test");
}

#[test]
fn failures_without_a_confirmed_configuration_fault_leave_public_delivery_eligible() {
    let (mut authority, admin) = setup();
    let generation = authority.active_sender().unwrap().generation;
    for reason in [
        MailFailureReason::RateLimit,
        MailFailureReason::DailyLimit,
        MailFailureReason::Timeout,
        MailFailureReason::NotReady,
        MailFailureReason::DeliveryNotAllowed,
        MailFailureReason::AddressSuppressed,
        MailFailureReason::Rejected,
        MailFailureReason::ServiceUnavailable,
    ] {
        assert_eq!(record(&mut authority, generation, reason), None);
        let policy = authority
            .update_settings(&admin, &SettingsChanges::default())
            .unwrap();
        assert!(policy.mail.permits_registration());
        assert_eq!(policy.last_mail_failure.unwrap().reason, reason);
    }
    let (_, delivery) = authority
        .prepare_email(
            "next",
            registration_email(&registration(1)),
            "next@qq.com",
            &[],
        )
        .unwrap();
    assert_eq!(delivery.mail_generation, generation);
}
