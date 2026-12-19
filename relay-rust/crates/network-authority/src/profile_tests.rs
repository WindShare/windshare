use super::*;

#[test]
fn nickname_deadline_follows_the_account_across_logins_and_restarts() {
    let mut authority = fixture();
    let secret = setup_secret(1);
    let first = authority.register("source", registration(1)).unwrap();
    for invalid in ["   ", "line\nbreak", &"春".repeat(33)] {
        assert!(matches!(
            authority
                .set_nickname(&secret, invalid)
                .unwrap_err()
                .downcast_ref::<Fault>(),
            Some(Fault::InvalidNickname)
        ));
    }
    let profile = authority.set_nickname(&secret, "  春风 🌱  ").unwrap();
    let nickname = profile.nickname.as_ref().unwrap();
    assert_eq!(nickname.value, "春风 🌱");
    assert_eq!(
        nickname.next_change_at,
        authority.environment.now + 30 * DAY_SECONDS
    );
    authority.environment.now += 1;
    assert_eq!(authority.set_nickname(&secret, "春风 🌱").unwrap(), profile);
    let verifier = test_verifier("correct horse battery");
    let login = authority
        .set_password("source", &secret, "alice", &verifier)
        .unwrap();
    assert_eq!(login.profile, profile);
    let sibling = authority.login("source", "alice", &verifier).unwrap();
    assert_eq!(first.account, sibling.account);
    let sibling_secret = sibling.credential_secret.unwrap();
    authority = Authority::new(authority.store, authority.environment, authority.signing).unwrap();
    authority.environment.now = nickname.next_change_at - 1;
    assert!(
        matches!(authority.set_nickname(&sibling_secret, "新名字").unwrap_err().downcast_ref::<Fault>(),
        Some(Fault::NicknameCooldown { profile: current }) if current == &profile)
    );
    authority.environment.now += 1;
    let next = authority.set_nickname(&sibling_secret, "新名字").unwrap();
    assert_eq!(
        next.nickname.unwrap().next_change_at,
        nickname.next_change_at + 30 * DAY_SECONDS
    );
    assert_eq!(next.revision, profile.revision + 1);
}

#[test]
fn provider_policy_matches_the_whole_domain_and_canonicalizes_aliases() {
    for address in [
        "one@qq.com",
        "vip@vip.qq.com",
        "first.last+tag@163.com",
        "Test@GMAIL.COM",
        "me@outlook.com",
        "me@live.cn",
        "me@icloud.com",
        "me@fastmail.com",
    ] {
        assert!(Mailbox::parse(address).is_ok(), "{address}");
    }
    let parsed = Mailbox::parse("  Alice+tag@QQ.COM ").unwrap();
    assert_eq!(parsed.as_str(), "Alice+tag@qq.com");
    assert_eq!(parsed.canonical(), "alice@qq.com");

    let gmail = Mailbox::parse("A.l.i.c.e+wind@GOOGLEMAIL.COM").unwrap();
    assert_eq!(gmail.as_str(), "A.l.i.c.e+wind@googlemail.com");
    assert_eq!(gmail.canonical(), "alice@gmail.com");
    assert_eq!(
        Mailbox::parse("alice@gmail.com").unwrap().canonical(),
        gmail.canonical()
    );
    assert_eq!(
        Mailbox::parse("first.last+tag@163.com")
            .unwrap()
            .canonical(),
        "first.last@163.com"
    );

    let extra = Mailbox::parse_extra_domains(
        " Example.EDU , bad_domain , -bad.org , 127.0.0.1 , sub.corp.cn ",
    );
    assert_eq!(extra, vec!["example.edu", "sub.corp.cn"]);
    assert_eq!(
        Mailbox::parse_with_extra_domains("User+lab@EXAMPLE.EDU", &extra)
            .unwrap()
            .canonical(),
        "user+lab@example.edu"
    );
    assert!(matches!(
        Mailbox::parse_with_extra_domains("user@other.edu", &extra),
        Err(Fault::UnsupportedEmail)
    ));

    for address in [
        "a@example.com",
        "a@sub.qq.com",
        "a@qq.com.example",
        "a@qԛ.com",
        "a@nodot",
        "a@-qq.com",
        "a@qq-.com",
        "@qq.com",
        "a@@qq.com",
        ".a@gmail.com",
        "a..b@gmail.com",
        "a b@gmail.com",
        "a\nb@qq.com",
    ] {
        assert!(Mailbox::parse(address).is_err(), "{address}");
    }
}

#[test]
fn proton_punctuation_is_transparent_only_within_each_proton_domain() {
    for domain in ["proton.me", "protonmail.com"] {
        let address = format!("A.l-i_ce+Work@{domain}");
        let mailbox = Mailbox::parse(&address).unwrap();
        assert_eq!(mailbox.as_str(), address);
        assert_eq!(mailbox.canonical(), format!("alice@{domain}"));
        assert_eq!(
            Mailbox::parse_with_extra_domains(&address, &[domain]).unwrap(),
            mailbox
        );
    }
    for domain in ["pm.me", "protonmail.ch"] {
        let address = format!("A.l-i_ce+Work@{domain}");
        assert!(matches!(
            Mailbox::parse(&address),
            Err(Fault::UnsupportedEmail)
        ));
        let mailbox = Mailbox::parse_with_extra_domains(&address, &[domain]).unwrap();
        assert_eq!(mailbox.as_str(), address);
        assert_eq!(mailbox.canonical(), format!("alice@{domain}"));
    }
    // Punctuation alone must never create a shared, empty local part.
    assert_ne!(
        Mailbox::parse("-@proton.me").unwrap().canonical(),
        Mailbox::parse("_@proton.me").unwrap().canonical(),
    );
    for domain in [
        "icloud.com",
        "me.com",
        "mac.com",
        "qq.com",
        "vip.qq.com",
        "foxmail.com",
    ] {
        let address = format!("a.l-i_ce@{domain}");
        assert_eq!(Mailbox::parse(&address).unwrap().canonical(), address);
    }
}

#[test]
fn only_the_current_code_for_the_target_account_and_new_mailbox_can_replace_email() {
    let mut authority = fixture();
    let first = setup_secret(1);
    let other = setup_secret(2);
    authority.register("one", registration(1)).unwrap();
    authority.register("two", registration(2)).unwrap();
    let original = Mailbox::parse("alice@qq.com").unwrap();
    let next = Mailbox::parse("alice@163.com").unwrap();
    let send = |authority: &mut Authority<Memory, Clock>, source: &str, email: &Mailbox| {
        authority
            .deliver_email(source, profile_email(&first), email)
            .unwrap()
    };
    let code = send(&mut authority, "one", &original);
    assert!(
        authority
            .confirm_email(&other, original.as_str(), &code.0.id, &code.1, &[])
            .is_err()
    );
    assert!(
        authority
            .confirm_email(&first, next.as_str(), &code.0.id, &code.1, &[])
            .is_err()
    );
    let verified = authority
        .confirm_email(&first, original.as_str(), &code.0.id, &code.1, &[])
        .unwrap();
    assert_eq!(verified.email.as_deref(), Some("alice@qq.com"));
    assert_eq!(
        authority
            .confirm_email(&first, original.as_str(), &code.0.id, &code.1, &[])
            .unwrap(),
        verified
    );
    let stale = send(&mut authority, "one", &next);
    let fresh = send(&mut authority, "one", &next);
    assert!(stale.0.delivery_revision.unwrap() > code.0.delivery_revision.unwrap());
    assert!(fresh.0.delivery_revision.unwrap() > stale.0.delivery_revision.unwrap());
    assert!(matches!(
        authority
            .confirm_email(&first, next.as_str(), &stale.0.id, &stale.1, &[])
            .unwrap_err()
            .downcast_ref::<Fault>(),
        Some(Fault::EmailCodeRejected)
    ));
    assert_eq!(authority.refresh(&first).unwrap().profile, verified);
    let changed = authority
        .confirm_email(&first, next.as_str(), &fresh.0.id, &fresh.1, &[])
        .unwrap();
    assert_eq!(changed.email.as_deref(), Some("alice@163.com"));
    assert_eq!(changed.revision, verified.revision + 1);
    assert!(
        authority
            .confirm_email(&first, original.as_str(), &code.0.id, &code.1, &[])
            .is_err()
    );
    assert!(authority.refresh(&other).unwrap().profile.email.is_none());
}

#[test]
fn sender_rotation_preserves_count_based_registration_and_recovery() {
    let mut authority = fixture();
    save(&mut authority.store, "account-count", &4_000u64).unwrap();
    let address = Mailbox::parse("returning@qq.com").unwrap();
    let mut owner = None;
    for (id, sender) in [(1, Some("new@windshare.test")), (2, None)] {
        authority.environment.mail_sender = Some(TEST_SENDER);
        let mut request = registration(id);
        let (challenge, code) = authority
            .deliver_email("source", registration_email(&request), &address)
            .unwrap();
        authority.environment.mail_sender = sender;
        request.answer(challenge.id.clone(), "typo".into());
        let error = authority.register("source", request.clone()).unwrap_err();
        assert!(matches!(error.downcast_ref::<Fault>(),
            Some(Fault::Verification { challenge: retry }) if retry.id == challenge.id));
        request.change_solution(code);
        let session = authority.register("source", request).unwrap();
        assert_eq!(session.profile.email.as_deref(), Some(address.as_str()));
        assert_eq!(session.account, *owner.get_or_insert(session.account));
        assert_eq!(authority.account_count().unwrap(), 4_001);
    }
}

#[test]
fn unavailable_delivery_preserves_the_last_code_and_spends_no_email_credit() {
    let mut authority = fixture();
    let settings = Settings {
        registration: RegistrationPolicy::Email,
        ..Settings::default()
    };
    save(&mut authority.store, "settings", &settings).unwrap();
    let mut request = registration(1);
    let address = Mailbox::parse("alice@qq.com").unwrap();
    let (challenge, code) = authority
        .deliver_email("source", registration_email(&request), &address)
        .unwrap();

    authority.environment.mail_sender = None;
    let writes = authority.store.put_count;
    let error = authority
        .deliver_email("source", registration_email(&request), &address)
        .unwrap_err();
    assert!(matches!(
        error.downcast_ref::<Fault>(),
        Some(Fault::RegistrationUnavailable)
    ));
    assert_eq!(authority.store.put_count, writes);

    request.answer(challenge.id, code);
    let session = authority.register("source", request.clone()).unwrap();
    assert_eq!(session.profile.email.as_deref(), Some(address.as_str()));
    let retry = authority
        .deliver_email("source", registration_email(&request), &address)
        .unwrap_err();
    assert!(matches!(
        retry.downcast_ref::<Fault>(),
        Some(Fault::RegistrationIssued)
    ));
}

#[test]
fn registration_codes_cannot_edit_profiles_and_expired_or_exhausted_codes_cannot_be_redeemed() {
    const ATTEMPT_LIMIT: u8 = 5;
    let mut authority = fixture();
    let secret = setup_secret(1);
    authority.register("one", registration(1)).unwrap();
    let address = Mailbox::parse("alice@gmail.com").unwrap();
    // Registration mail is refused until the active registration mode requires email.
    assert!(matches!(
        authority
            .deliver_email("one", registration_email(&registration(2)), &address)
            .unwrap_err()
            .downcast_ref::<Fault>(),
        Some(Fault::Denied { reason }) if reason == "email_registration_disabled"
    ));
    let mut settings = authority.settings().unwrap();
    settings.registration = RegistrationPolicy::Email;
    save(&mut authority.store, "settings", &settings).unwrap();
    // An already-registered setup secret cannot request registration mail.
    assert!(matches!(
        authority
            .deliver_email("one", registration_email(&registration(1)), &address)
            .unwrap_err()
            .downcast_ref::<Fault>(),
        Some(Fault::RegistrationIssued)
    ));
    let admission = authority
        .deliver_email("one", registration_email(&registration(2)), &address)
        .unwrap();
    assert_eq!(admission.1.len(), 6);
    assert!(admission.1.bytes().all(|byte| byte.is_ascii_digit()));
    assert!(
        authority
            .confirm_email(
                &secret,
                address.as_str(),
                &admission.0.id,
                &admission.1,
                &[]
            )
            .is_err()
    );
    let expired = authority
        .deliver_email("one", profile_email(&secret), &address)
        .unwrap();
    authority.environment.now = expired.0.expires_at;
    assert!(
        authority
            .confirm_email(&secret, address.as_str(), &expired.0.id, &expired.1, &[])
            .is_err()
    );
    let code = authority
        .deliver_email("one", profile_email(&secret), &address)
        .unwrap();
    for attempt in 1..=ATTEMPT_LIMIT {
        let fault = authority
            .confirm_email(&secret, address.as_str(), &code.0.id, "wrong", &[])
            .unwrap_err()
            .downcast::<Fault>()
            .unwrap();
        if attempt == ATTEMPT_LIMIT {
            assert!(matches!(fault, Fault::EmailCodeRejected));
        } else {
            assert!(matches!(fault, Fault::EmailCodeIncorrect));
        }
    }
    assert!(
        authority
            .confirm_email(&secret, address.as_str(), &code.0.id, &code.1, &[])
            .is_err()
    );
    let id = authority.refresh(&secret).unwrap().credential;
    authority.revoke_credential("source", &secret, id).unwrap();
    assert!(
        authority
            .deliver_email("one", profile_email(&secret), &address)
            .is_err()
    );
    assert!(authority.set_nickname(&secret, "wind").is_err());
}

#[test]
fn email_refill_starts_at_the_first_send_after_full_recovery() {
    let mut authority = fixture();
    let settings = Settings {
        registration: RegistrationPolicy::Email,
        ..Settings::default()
    };
    save(&mut authority.store, "settings", &settings).unwrap();
    let address = Mailbox::parse("alice@gmail.com").unwrap();
    let request = registration(1);
    let start = authority.environment.now;
    let mut send_at = |offset| {
        authority.environment.now = start + offset;
        authority.deliver_email("source", registration_email(&request), &address)
    };

    send_at(0).unwrap();
    // The recipient bucket was full at 600s. Its next credit is due 600s after the new send.
    for offset in [1140, 1160, 1180] {
        send_at(offset).unwrap();
    }
    assert!(matches!(
        send_at(1200).unwrap_err().downcast_ref::<Fault>(),
        Some(Fault::RateLimited { retry_after: 540 })
    ));
}

#[test]
fn email_delivery_throttles_atomically_by_recipient_account_and_global_buckets() {
    let mut authority = fixture();
    let mut settings = authority.settings().unwrap();
    settings.registration = RegistrationPolicy::Email;
    save(&mut authority.store, "settings", &settings).unwrap();

    // Rotating source IPs across canonical aliases hits the per-recipient bucket.
    for (idx, alias) in [
        "victim@gmail.com",
        "V.i.c.t.i.m+1@googlemail.com",
        "victim+2@gmail.com",
    ]
    .into_iter()
    .enumerate()
    {
        let attempt = registration(10 + u8::try_from(idx).unwrap());
        let address = Mailbox::parse(alias).unwrap();
        let (_, code) = authority
            .deliver_email(&format!("ip-{idx}"), registration_email(&attempt), &address)
            .unwrap();
        assert_eq!(code.len(), 6);
        assert!(code.bytes().all(|byte| byte.is_ascii_digit()));
    }
    let blocked = authority
        .deliver_email(
            "innocent-ip",
            registration_email(&registration(14)),
            &Mailbox::parse("v.i.c.t.i.m+3@gmail.com").unwrap(),
        )
        .unwrap_err();
    assert!(matches!(
        blocked.downcast_ref::<Fault>(),
        Some(Fault::RateLimited { retry_after: 600 })
    ));
    // Rejection on email-recipient must not drain the caller's source bucket.
    for idx in 0..3u8 {
        let address = Mailbox::parse(&format!("other{idx}@qq.com")).unwrap();
        authority
            .deliver_email(
                "innocent-ip",
                registration_email(&registration(20 + idx)),
                &address,
            )
            .unwrap();
    }

    // Account profile delivery throttles one account rotating across IPs and addresses.
    settings.registration = RegistrationPolicy::Automatic;
    save(&mut authority.store, "settings", &settings).unwrap();
    let secret = setup_secret(30);
    authority.register("acct-seed", registration(30)).unwrap();
    for idx in 0..3u8 {
        let address = Mailbox::parse(&format!("acct{idx}@163.com")).unwrap();
        authority
            .deliver_email(&format!("acct-ip-{idx}"), profile_email(&secret), &address)
            .unwrap();
    }
    let acct_limited = authority
        .deliver_email(
            "acct-ip-extra",
            profile_email(&secret),
            &Mailbox::parse("acct9@163.com").unwrap(),
        )
        .unwrap_err();
    assert!(matches!(
        acct_limited.downcast_ref::<Fault>(),
        Some(Fault::RateLimited { retry_after: 300 })
    ));

    // Exhaust the remaining global delivery burst (60 total; 9 spent above).
    settings.registration = RegistrationPolicy::Email;
    save(&mut authority.store, "settings", &settings).unwrap();
    for idx in 0..51u8 {
        let address = Mailbox::parse(&format!("global{idx}@qq.com")).unwrap();
        authority
            .deliver_email(
                &format!("global-ip-{idx}"),
                registration_email(&registration(40 + idx)),
                &address,
            )
            .unwrap();
    }
    let global_limited = authority
        .deliver_email(
            "fresh-ip",
            registration_email(&registration(95)),
            &Mailbox::parse("fresh@qq.com").unwrap(),
        )
        .unwrap_err();
    assert!(matches!(
        global_limited.downcast_ref::<Fault>(),
        Some(Fault::RateLimited { retry_after: 10 })
    ));
    authority.environment.now += 10;
    authority
        .deliver_email(
            "fresh-ip",
            registration_email(&registration(95)),
            &Mailbox::parse("fresh@qq.com").unwrap(),
        )
        .unwrap();
}

#[test]
fn canonical_email_uniqueness_protects_profiles_and_releases_moved_addresses() {
    let mut authority = fixture();
    let first = setup_secret(1);
    let second = setup_secret(2);
    authority.register("one", registration(1)).unwrap();
    authority.register("two", registration(2)).unwrap();

    // Account 1 binds alice@gmail.com (confirm accepts trimmed whitespace around the 6-digit OTP).
    let gmail = Mailbox::parse("alice@gmail.com").unwrap();
    let (challenge, code) = authority
        .deliver_email("one", profile_email(&first), &gmail)
        .unwrap();
    authority
        .confirm_email(
            &first,
            gmail.as_str(),
            &challenge.id,
            &format!("  {code}\n"),
            &[],
        )
        .unwrap();

    // Account 2 cannot enumerate or claim an alias of Account 1's canonical mailbox.
    let alias = Mailbox::parse("A.l.i.c.e+dup@googlemail.com").unwrap();
    let (dup_challenge, dup_code) = authority
        .deliver_email("two", profile_email(&second), &alias)
        .unwrap();
    assert!(matches!(
        authority
            .confirm_email(&second, alias.as_str(), &dup_challenge.id, "000000", &[])
            .unwrap_err()
            .downcast_ref::<Fault>(),
        Some(Fault::EmailCodeIncorrect)
    ));
    assert!(matches!(
        authority
            .confirm_email(&second, alias.as_str(), &dup_challenge.id, &dup_code, &[])
            .unwrap_err()
            .downcast_ref::<Fault>(),
        Some(Fault::Denied { reason }) if reason == "email_taken"
    ));
    assert!(authority.refresh(&second).unwrap().profile.email.is_none());

    // Account 1 may update its own display variant and release the old canonical mailbox on change.
    let self_variant = Mailbox::parse("Alice+desk@gmail.com").unwrap();
    let (var_challenge, var_code) = authority
        .deliver_email("one", profile_email(&first), &self_variant)
        .unwrap();
    let updated = authority
        .confirm_email(
            &first,
            self_variant.as_str(),
            &var_challenge.id,
            &var_code,
            &[],
        )
        .unwrap();
    assert_eq!(updated.email.as_deref(), Some("Alice+desk@gmail.com"));

    let moved = Mailbox::parse("alice@163.com").unwrap();
    let (move_challenge, move_code) = authority
        .deliver_email("one", profile_email(&first), &moved)
        .unwrap();
    authority
        .confirm_email(&first, moved.as_str(), &move_challenge.id, &move_code, &[])
        .unwrap();
    authority.environment.now += 600;
    let reclaim = Mailbox::parse("alice@gmail.com").unwrap();
    let (reclaim_challenge, reclaim_code) = authority
        .deliver_email("two", profile_email(&second), &reclaim)
        .unwrap();
    let claimed = authority
        .confirm_email(
            &second,
            reclaim.as_str(),
            &reclaim_challenge.id,
            &reclaim_code,
            &[],
        )
        .unwrap();
    assert_eq!(claimed.email.as_deref(), Some("alice@gmail.com"));
}

fn email_registration_authority() -> Authority<Memory, Clock> {
    let mut authority = fixture();
    let settings = Settings {
        registration: RegistrationPolicy::Email,
        ..Settings::default()
    };
    save(&mut authority.store, "settings", &settings).unwrap();
    authority
}

fn verified_email_registration(
    authority: &mut Authority<Memory, Clock>,
    source: &str,
    secret_byte: u8,
    address: &str,
    extra_domains: &[String],
) -> Registration {
    let request = registration(secret_byte);
    let (to, delivery) = authority
        .prepare_email(source, registration_email(&request), address, extra_domains)
        .unwrap();
    assert_eq!(to, address);
    let code = delivery.code().to_owned();
    let challenge = delivery
        .accepted(&mut authority.store, authority.environment.now())
        .unwrap();
    Registration::Verify {
        client_secret: request.client_secret().to_owned(),
        challenge: challenge.id,
        solution: format!(" {code} "),
    }
}

#[test]
fn domain_removal_preserves_recovery_and_only_allows_exact_binding_retries() {
    let mut authority = email_registration_authority();
    let secret = setup_secret(1);
    let old = "alice@qq.com";
    let registration = verified_email_registration(&mut authority, "home", 1, old, &[]);
    let original = authority.register("home", registration).unwrap();

    let domains = Mailbox::parse_extra_domains("pm.me");
    let next = "Alice+work@pm.me";
    let (_, delivery) = authority
        .prepare_email("office", profile_email(&secret), next, &domains)
        .unwrap();
    let code = delivery.code().to_owned();
    let proof = delivery
        .accepted(&mut authority.store, authority.environment.now())
        .unwrap();
    assert!(matches!(
        authority
            .confirm_email(&secret, next, &proof.id, &code, &[])
            .unwrap_err()
            .downcast_ref::<Fault>(),
        Some(Fault::UnsupportedEmail)
    ));
    assert_eq!(
        authority.refresh(&secret).unwrap().profile,
        original.profile
    );
    let recovery = verified_email_registration(&mut authority, "phone", 2, old, &[]);
    assert_eq!(
        authority.register("phone", recovery).unwrap().account,
        original.account
    );

    let updated = authority
        .confirm_email(&secret, next, &proof.id, &code, &domains)
        .unwrap();
    assert_eq!(updated.revision, original.profile.revision + 1);
    assert_eq!(
        authority
            .confirm_email(&secret, " Alice+work@PM.ME ", &proof.id, &code, &[])
            .unwrap(),
        updated
    );
    // The alias has the same ownership key but would replace the delivery address.
    assert!(matches!(
        authority
            .confirm_email(&secret, "alice@pm.me", &proof.id, &code, &[])
            .unwrap_err()
            .downcast_ref::<Fault>(),
        Some(Fault::UnsupportedEmail)
    ));
    assert_eq!(authority.refresh(&secret).unwrap().profile, updated);
}

#[test]
fn proton_aliases_recover_one_account_and_share_the_recipient_limit() {
    let mut authority = email_registration_authority();
    let original = "A.li-ce+Work@proton.me";
    let first = verified_email_registration(&mut authority, "home", 1, original, &[]);
    let session = authority.register("home", first).unwrap();
    for (source, secret, alias) in [
        ("phone", 2, "ali_ce@proton.me"),
        ("laptop", 3, "alice@proton.me"),
    ] {
        let request = verified_email_registration(&mut authority, source, secret, alias, &[]);
        let recovered = authority.register(source, request).unwrap();
        assert_eq!(recovered.account, session.account);
        assert_eq!(recovered.profile.email.as_deref(), Some(original));
    }
    assert_eq!(authority.account_count().unwrap(), 1);
    let denied = authority
        .deliver_email(
            "desktop",
            registration_email(&registration(4)),
            &Mailbox::parse("al.ice+new@proton.me").unwrap(),
        )
        .unwrap_err();
    assert!(matches!(
        denied.downcast_ref::<Fault>(),
        Some(Fault::RateLimited { .. })
    ));
}

#[test]
fn optional_proton_domains_keep_separate_accounts_and_recipient_limits() {
    let mut authority = email_registration_authority();
    let extra = Mailbox::parse_extra_domains("PM.ME, protonmail.ch");
    let mut register = |source, secret, address: &str| {
        let request = verified_email_registration(&mut authority, source, secret, address, &extra);
        authority.register(source, request).unwrap().account
    };
    let first = register("home", 1, "A.li-ce+Work@pm.me");
    assert_eq!(register("phone", 2, "alice@pm.me"), first);
    assert_eq!(register("laptop", 3, "ali_ce@pm.me"), first);
    let other = register("home", 4, "alice@protonmail.ch");
    assert_ne!(first, other);
    assert_eq!(register("phone", 5, "ali.ce+work@protonmail.ch"), other);
    let Err(denied) = authority.prepare_email(
        "desktop",
        registration_email(&registration(6)),
        "alice+new@pm.me",
        &extra,
    ) else {
        panic!("Proton aliases must share the recipient limit");
    };
    assert!(matches!(
        denied.downcast_ref::<Fault>(),
        Some(Fault::RateLimited { .. })
    ));

    // Removing a domain from the allowlist must not strand a prior binding.
    let secret = setup_secret(1);
    let next = Mailbox::parse("alice@proton.me").unwrap();
    let (challenge, code) = authority
        .deliver_email("office", profile_email(&secret), &next)
        .unwrap();
    authority
        .confirm_email(&secret, next.as_str(), &challenge.id, &code, &[])
        .unwrap();
    let mailbox = |address: &str| Mailbox::parse_with_extra_domains(address, &extra).unwrap();
    assert_eq!(
        authority.email_owner(&mailbox("alice@pm.me")).unwrap(),
        None
    );
    assert_eq!(
        authority
            .email_owner(&mailbox("alice@protonmail.ch"))
            .unwrap(),
        Some(other)
    );
}

#[test]
fn configured_domains_keep_distinct_recovery_addresses_and_release_the_exact_binding() {
    let mut authority = email_registration_authority();
    let extra = Mailbox::parse_extra_domains("partner.edu");
    let mut register = |secret, address: &str| {
        let request = verified_email_registration(&mut authority, "home", secret, address, &extra);
        authority.register("home", request).unwrap()
    };
    let tagged = "alice+work@partner.edu";
    let first = register(1, tagged);
    let other = register(2, "alice@partner.edu");
    assert_ne!(first.account, other.account);
    assert_eq!(register(3, "ALICE+WORK@partner.edu").account, first.account);

    // An operator may remove the partner domain before a user changes their email.
    let secret = setup_secret(1);
    let next = Mailbox::parse("alice@protonmail.com").unwrap();
    let (challenge, code) = authority
        .deliver_email("office", profile_email(&secret), &next)
        .unwrap();
    authority
        .confirm_email(&secret, next.as_str(), &challenge.id, &code, &[])
        .unwrap();
    let mailbox = |address: &str| Mailbox::parse_with_extra_domains(address, &extra).unwrap();
    assert_eq!(authority.email_owner(&mailbox(tagged)).unwrap(), None);
    assert_eq!(
        authority
            .email_owner(&mailbox("alice@partner.edu"))
            .unwrap(),
        Some(other.account)
    );
}

#[test]
fn custom_domain_recipient_limits_preserve_tags_but_ignore_case() {
    let mut authority = email_registration_authority();
    let extra = Mailbox::parse_extra_domains("partner.edu");
    let mut send = |source, secret, address: &str| {
        authority.prepare_email(
            source,
            registration_email(&registration(secret)),
            address,
            &extra,
        )
    };
    for (source, secret) in [("home", 1), ("office", 2), ("phone", 3)] {
        send(source, secret, "alice+work@partner.edu").unwrap();
    }
    // A fresh source isolates the recipient budget from the source budget.
    assert!(matches!(
        send("laptop", 4, "ALICE+WORK@partner.edu"),
        Err(error) if matches!(error.downcast_ref::<Fault>(), Some(Fault::RateLimited { .. }))
    ));
    send("laptop", 5, "alice@partner.edu").unwrap();
    send("laptop", 6, "alice+home@partner.edu").unwrap();
}

#[test]
fn changing_email_releases_the_identity_recorded_at_verification() {
    let mut authority = email_registration_authority();
    let extra = Mailbox::parse_extra_domains("partner.edu");
    let base = "alice@partner.edu";
    let tagged = "alice+work@partner.edu";
    let first = verified_email_registration(&mut authority, "home", 1, base, &extra);
    let account = authority.register("home", first).unwrap().account;
    let mut stored = authority.ensure_account(account).unwrap();
    // Simulate a binding created when this domain treated tags as aliases.
    stored.profile.email = Some(
        serde_json::from_value(serde_json::json!({
            "address": tagged, "canonical": base,
        }))
        .unwrap(),
    );
    save(&mut authority.store, &key("account", &account), &stored).unwrap();

    let secret = setup_secret(1);
    let profile = authority.set_nickname(&secret, "Alice").unwrap();
    assert_eq!(profile.email.as_deref(), Some(tagged));
    let next = Mailbox::parse("alice@proton.me").unwrap();
    let (challenge, code) = authority
        .deliver_email("office", profile_email(&secret), &next)
        .unwrap();
    authority
        .confirm_email(&secret, next.as_str(), &challenge.id, &code, &[])
        .unwrap();

    let released = verified_email_registration(&mut authority, "phone", 2, base, &extra);
    assert_ne!(
        authority.register("phone", released).unwrap().account,
        account
    );
}

#[test]
fn email_registration_recovers_existing_accounts_and_blocks_evasion() {
    let mut authority = fixture();
    let admin = authority
        .initialize("init", "init", "admin", "correct horse battery")
        .unwrap();
    let mut settings = authority.settings().unwrap();
    settings.registration = RegistrationPolicy::Email;
    save(&mut authority.store, "settings", &settings).unwrap();

    let first_request =
        verified_email_registration(&mut authority, "home", 1, "alice@gmail.com", &[]);
    let first_session = authority.register("home", first_request.clone()).unwrap();
    authority
        .set_nickname(first_request.client_secret(), "Alice")
        .unwrap();

    // Passwordless registration with a canonical alias recovers Account 1 with a sibling credential.
    let rec_request = verified_email_registration(
        &mut authority,
        "laptop",
        3,
        "a.l.i.c.e+laptop@googlemail.com",
        &[],
    );
    let recovered = authority.register("laptop", rec_request).unwrap();
    assert_eq!(recovered.account, first_session.account);
    assert_ne!(recovered.credential, first_session.credential);
    assert_eq!(authority.account_count().unwrap(), 1);
    assert_eq!(
        recovered
            .profile
            .nickname
            .as_ref()
            .map(|n| n.value.as_str()),
        Some("Alice")
    );
    let retry = authority.register("laptop", registration(3)).unwrap();
    assert_eq!(retry.account, recovered.account);
    assert_eq!(retry.credential, recovered.credential);

    // Blocking Account 1 stops email recovery and burns the OTP so it cannot replay after unblock.
    authority
        .block(
            &admin,
            Block::Account {
                id: first_session.account,
                blocked: true,
            },
        )
        .unwrap();
    authority.environment.now += 600;
    let evade = verified_email_registration(
        &mut authority,
        "evade-ip",
        5,
        "a.l.i.c.e+evade@gmail.com",
        &[],
    );
    assert!(matches!(
        authority
            .register("evade-ip", evade.clone())
            .unwrap_err()
            .downcast_ref::<Fault>(),
        Some(Fault::Denied { reason }) if reason == "account_blocked"
    ));
    authority
        .block(
            &admin,
            Block::Account {
                id: first_session.account,
                blocked: false,
            },
        )
        .unwrap();
    assert!(matches!(
        authority
            .register("evade-ip", evade)
            .unwrap_err()
            .downcast_ref::<Fault>(),
        Some(Fault::Verification { challenge }) if challenge.id.is_empty()
    ));
}

#[test]
fn email_recipient_account_and_global_throttles_survive_utc_day_rollover() {
    let mut authority = fixture();
    let next_midnight = (authority.environment.now / DAY_SECONDS + 1) * DAY_SECONDS;
    authority.environment.now = next_midnight - 5;
    let mut settings = authority.settings().unwrap();
    settings.registration = RegistrationPolicy::Email;
    save(&mut authority.store, "settings", &settings).unwrap();

    // Exhaust email-recipient (3) at 5s before UTC midnight.
    let victim = Mailbox::parse("victim@gmail.com").unwrap();
    for idx in 0..3u8 {
        authority
            .deliver_email(
                &format!("r-ip-{idx}"),
                registration_email(&registration(1 + idx)),
                &victim,
            )
            .unwrap();
    }
    let unkeyed_recipient = URL_SAFE_NO_PAD.encode(crate::registration::digest(victim.canonical()));
    let recipient_rows = authority
        .store
        .scan("throttle/email-recipient/", None)
        .unwrap();
    assert_eq!(recipient_rows.len(), 1);
    assert!(!recipient_rows[0].0.contains(victim.canonical()));
    assert!(!recipient_rows[0].0.contains(&unkeyed_recipient));

    // Exhaust email-account (3).
    settings.registration = RegistrationPolicy::Automatic;
    save(&mut authority.store, "settings", &settings).unwrap();
    let secret = setup_secret(10);
    authority.register("acct-seed", registration(10)).unwrap();
    for idx in 0..3u8 {
        let mailbox = Mailbox::parse(&format!("acct{idx}@163.com")).unwrap();
        authority
            .deliver_email(&format!("a-ip-{idx}"), profile_email(&secret), &mailbox)
            .unwrap();
    }

    // Exhaust remaining email-global burst (54 left of 60).
    settings.registration = RegistrationPolicy::Email;
    save(&mut authority.store, "settings", &settings).unwrap();
    for idx in 0..54u8 {
        let mailbox = Mailbox::parse(&format!("g{idx}@qq.com")).unwrap();
        authority
            .deliver_email(
                &format!("g-ip-{idx}"),
                registration_email(&registration(20 + idx)),
                &mailbox,
            )
            .unwrap();
    }

    // Crossing UTC midnight must not reset global, account, or recipient cooldowns.
    authority.environment.now = next_midnight;
    let global_err = authority
        .deliver_email(
            "post-ip-1",
            registration_email(&registration(100)),
            &Mailbox::parse("fresh1@qq.com").unwrap(),
        )
        .unwrap_err();
    assert!(matches!(
        global_err.downcast_ref::<Fault>(),
        Some(Fault::RateLimited { retry_after: 5 })
    ));

    authority.environment.now += 5;
    let recipient_err = authority
        .deliver_email("post-ip-2", registration_email(&registration(101)), &victim)
        .unwrap_err();
    assert!(matches!(
        recipient_err.downcast_ref::<Fault>(),
        Some(Fault::RateLimited { retry_after: 590 })
    ));

    let account_err = authority
        .deliver_email(
            "post-ip-3",
            profile_email(&secret),
            &Mailbox::parse("fresh2@qq.com").unwrap(),
        )
        .unwrap_err();
    assert!(matches!(
        account_err.downcast_ref::<Fault>(),
        Some(Fault::RateLimited { retry_after: 290 })
    ));

    // Pepper rotation must also preserve account and global limits.
    authority.environment.peppers = PepperRing::parse(&format!(
        "v2:{},v1:{}",
        URL_SAFE_NO_PAD.encode([0xa5_u8; 32]),
        URL_SAFE_NO_PAD.encode([0x5a_u8; 32])
    ))
    .unwrap();
    let account_after_pepper = authority
        .deliver_email(
            "post-ip-4",
            profile_email(&secret),
            &Mailbox::parse("fresh3@qq.com").unwrap(),
        )
        .unwrap_err();
    assert!(matches!(
        account_after_pepper.downcast_ref::<Fault>(),
        Some(Fault::RateLimited { retry_after: 290 })
    ));

    // Only the single refilled global token is available; spending it immediately re-throttles.
    authority
        .deliver_email(
            "post-ip-5",
            registration_email(&registration(102)),
            &Mailbox::parse("fresh4@qq.com").unwrap(),
        )
        .unwrap();
    let global_after_pepper = authority
        .deliver_email(
            "post-ip-6",
            registration_email(&registration(103)),
            &Mailbox::parse("fresh5@qq.com").unwrap(),
        )
        .unwrap_err();
    assert!(matches!(
        global_after_pepper.downcast_ref::<Fault>(),
        Some(Fault::RateLimited { retry_after: 10 })
    ));
}
