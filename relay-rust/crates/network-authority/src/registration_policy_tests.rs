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
    request.challenge = Some(challenge.id.clone());
    request.solution = Some(code);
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
            typo.solution = Some("typo".into());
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
fn an_existing_work_challenge_cannot_displace_email_recovery_or_account_blocks() {
    let mut authority = fixture();
    let admin = authority
        .initialize("init", "init", "admin", "correct horse battery")
        .unwrap();
    set_policy(&mut authority, RegistrationPolicy::Email);
    let (owner, _) = deliver(&mut authority, 1);
    let id = authority.register("home", owner).unwrap().account;
    let (answer, _) = deliver(&mut authority, 2);
    set_policy(&mut authority, RegistrationPolicy::ProofOfWork);
    assert!(matches!(rejected(&mut authority, &registration(2)),
        Fault::Verification { challenge } if challenge.mode == RegistrationMode::ProofOfWork));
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
fn only_a_new_application_can_skip_an_unfinished_email_step() {
    let mut authority = fixture();
    set_policy(&mut authority, RegistrationPolicy::Email);
    let (answer, _) = deliver(&mut authority, 1);
    set_policy(&mut authority, RegistrationPolicy::Automatic);
    for incomplete in [
        Registration {
            solution: None,
            ..answer.clone()
        },
        Registration {
            challenge: None,
            ..answer
        },
    ] {
        assert!(matches!(
            rejected(&mut authority, &incomplete),
            Fault::Invalid
        ));
    }
    assert_eq!(authority.account_count().unwrap(), 0);
    let fresh = authority.register("home", registration(1)).unwrap();
    assert!(fresh.profile.email.is_none());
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
    typo.solution = Some("typo".into());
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
