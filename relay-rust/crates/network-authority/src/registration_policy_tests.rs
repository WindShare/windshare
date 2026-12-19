use super::*;

const ADDRESS: &str = "alice@qq.com";

fn set_policy(authority: &mut Authority<Memory, Clock>, registration: RegistrationPolicy) {
    let settings = Settings {
        registration,
        ..authority.settings().unwrap()
    };
    save(&mut authority.store, "settings", &settings).unwrap();
}

fn deliver(authority: &mut Authority<Memory, Clock>, device: u8) -> (Registration, Challenge) {
    let mut request = registration(device);
    let (challenge, code) = authority
        .deliver_email(
            "home",
            registration_email(&request),
            &Mailbox::parse(ADDRESS).unwrap(),
        )
        .unwrap();
    request.answer(challenge.id.clone(), code);
    (request, challenge)
}

fn rejected(authority: &mut Authority<Memory, Clock>, request: &Registration) -> Fault {
    authority
        .register("home", request.clone())
        .unwrap_err()
        .downcast()
        .unwrap()
}

#[test]
fn issued_email_identifies_both_new_and_returning_devices_after_a_policy_change() {
    for next in [
        RegistrationPolicy::Automatic,
        RegistrationPolicy::ProofOfWork,
    ] {
        let mut authority = fixture();
        let mut owner = None;
        for device in [1, 2] {
            set_policy(&mut authority, RegistrationPolicy::Email);
            authority.environment.mail_sender = Some(TEST_SENDER);
            let (answer, challenge) = deliver(&mut authority, device);
            set_policy(&mut authority, next);
            authority.environment.mail_sender = None;

            let mut typo = answer.clone();
            typo.change_solution("typo".into());
            assert!(matches!(rejected(&mut authority, &typo),
                Fault::Verification { challenge: retry } if retry == challenge));

            let session = authority.register("home", answer.clone()).unwrap();
            assert_eq!(session.profile.email.as_deref(), Some(ADDRESS));
            assert_eq!(session.account, *owner.get_or_insert(session.account));
            assert_eq!(authority.account_count().unwrap(), 1);
            let retry = authority.register("home", answer).unwrap();
            assert_eq!(retry.credential, session.credential);
        }
    }
}

#[test]
fn switching_to_work_preserves_email_recovery_and_account_blocks() {
    let mut authority = fixture();
    let admin = authority
        .initialize("init", "init", "admin", "correct horse battery")
        .unwrap();
    set_policy(&mut authority, RegistrationPolicy::Email);
    let (owner, _) = deliver(&mut authority, 1);
    let id = authority.register("home", owner).unwrap().account;
    let (answer, delivery) = deliver(&mut authority, 2);
    set_policy(&mut authority, RegistrationPolicy::ProofOfWork);
    assert!(matches!(rejected(&mut authority, &registration(2)),
        Fault::Verification { challenge } if challenge == delivery));
    authority
        .block(&admin, Block::Account { id, blocked: true })
        .unwrap();
    assert!(matches!(rejected(&mut authority, &answer),
        Fault::Denied { reason } if reason == "account_blocked"));
    authority
        .block(&admin, Block::Account { id, blocked: false })
        .unwrap();
    assert!(matches!(
        rejected(&mut authority, &answer),
        Fault::RegistrationChanged
    ));
    assert_eq!(authority.account_count().unwrap(), 1);
}

#[test]
fn intent_requires_the_matching_fields() {
    for (body, valid) in [
        (serde_json::json!({}), false),
        (serde_json::json!({"intent":"apply"}), true),
        (serde_json::json!({"intent":"inspect"}), true),
        (
            serde_json::json!({"intent":"verify","challenge":"id","solution":"answer"}),
            true,
        ),
        (
            serde_json::json!({"intent":"apply","challenge":"id"}),
            false,
        ),
        (
            serde_json::json!({"intent":"inspect","solution":"answer"}),
            false,
        ),
        (
            serde_json::json!({"intent":"verify","challenge":"id"}),
            false,
        ),
        (
            serde_json::json!({"intent":"verify","solution":"answer"}),
            false,
        ),
    ] {
        let mut request = body.clone();
        request["client_secret"] = setup_secret(1).into();
        assert_eq!(
            serde_json::from_value::<Registration>(request).is_ok(),
            valid,
            "{body}"
        );
    }
}

#[test]
fn only_an_application_can_create_an_automatic_account() {
    let mut authority = fixture();
    let inspect = inspection(1);
    assert!(matches!(
        rejected(&mut authority, &inspect),
        Fault::RegistrationAvailable
    ));
    assert_eq!(authority.account_count().unwrap(), 0);
    let issued = authority.register("home", registration(1)).unwrap();
    assert_eq!(
        authority.register("home", inspect).unwrap().credential,
        issued.credential
    );
    assert_eq!(authority.account_count().unwrap(), 1);
}

#[test]
fn a_late_inspection_or_application_cannot_displace_mailbox_recovery() {
    let mut authority = fixture();
    set_policy(&mut authority, RegistrationPolicy::Email);
    let (owner, _) = deliver(&mut authority, 1);
    let original = authority.register("home", owner).unwrap().account;
    let mut request = registration(2);
    let (_, mail) = authority
        .prepare_email("home", registration_email(&request), ADDRESS, &[])
        .unwrap();
    let code = mail.code().to_owned();
    set_policy(&mut authority, RegistrationPolicy::Automatic);
    for request in [inspection(2), registration(2)] {
        assert!(matches!(
            rejected(&mut authority, &request),
            Fault::RegistrationSending
        ));
    }
    let delivery = mail
        .accepted(&mut authority.store, authority.environment.now())
        .unwrap();
    for request in [inspection(2), registration(2)] {
        assert!(
            matches!(rejected(&mut authority, &request), Fault::Verification { challenge } if challenge == delivery)
        );
    }
    request.answer(delivery.id, code);
    assert_eq!(
        authority.register("home", request).unwrap().account,
        original
    );
    assert_eq!(authority.account_count().unwrap(), 1);
}

#[test]
fn abandoned_sends_only_hold_their_own_registration_until_the_last_call_finishes() {
    let mut authority = fixture();
    set_policy(&mut authority, RegistrationPolicy::Email);
    let request = registration(1);
    let send = |authority: &mut Authority<Memory, Clock>| {
        authority
            .prepare_email("home", registration_email(&request), ADDRESS, &[])
            .unwrap()
            .1
    };
    let first = send(&mut authority);
    let second = send(&mut authority);
    set_policy(&mut authority, RegistrationPolicy::Automatic);
    authority.register("home", registration(2)).unwrap();
    drop(second);
    assert!(matches!(
        rejected(&mut authority, &request),
        Fault::RegistrationSending
    ));
    drop(first);
    authority.register("home", request).unwrap();
    assert_eq!(authority.account_count().unwrap(), 2);
}

#[test]
fn an_accepted_resend_cannot_replace_a_completed_verification() {
    let mut authority = fixture();
    set_policy(&mut authority, RegistrationPolicy::Email);
    let (answer, _) = deliver(&mut authority, 1);
    let (_, resend) = authority
        .prepare_email("home", registration_email(&answer), ADDRESS, &[])
        .unwrap();
    let issued = authority.register("home", answer).unwrap();
    let result = resend.accepted(&mut authority.store, authority.environment.now());
    assert!(matches!(
        result.unwrap_err().downcast::<Fault>().unwrap(),
        Fault::RegistrationIssued
    ));
    assert_eq!(
        authority.register("home", registration(1)).unwrap().account,
        issued.account
    );
}

#[test]
fn stale_email_answers_never_turn_into_automatic_registration() {
    let mut authority = fixture();
    set_policy(&mut authority, RegistrationPolicy::Email);
    let (replaced, _) = deliver(&mut authority, 1);
    let (latest, challenge) = deliver(&mut authority, 1);
    let (expired, deadline) = deliver(&mut authority, 2);
    set_policy(&mut authority, RegistrationPolicy::Automatic);
    assert!(matches!(
        rejected(&mut authority, &replaced),
        Fault::RegistrationChanged
    ));
    let mut typo = latest.clone();
    typo.change_solution("typo".into());
    for _ in 0..4 {
        assert!(matches!(rejected(&mut authority, &typo),
            Fault::Verification { challenge: retry } if retry == challenge));
    }
    assert!(matches!(
        rejected(&mut authority, &typo),
        Fault::RegistrationChanged
    ));
    assert!(matches!(
        rejected(&mut authority, &latest),
        Fault::RegistrationChanged
    ));
    authority.environment.now = deadline.expires_at;
    assert!(matches!(
        rejected(&mut authority, &expired),
        Fault::RegistrationChanged
    ));
    assert_eq!(authority.account_count().unwrap(), 0);

    // Only a fresh request may accept the relaxed policy.
    let fresh = authority.register("home", registration(2)).unwrap();
    assert!(fresh.profile.email.is_none());
    assert_eq!(authority.account_count().unwrap(), 1);
}
