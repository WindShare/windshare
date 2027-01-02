use super::*;
use sha2::{Digest, Sha256};
use windshare_relay_access::ticket::PairingTicket;

#[test]
fn account_contract_vectors_match_go_and_browser() {
    let mut authority = fixture();
    let session = authority.register("vector", registration(90)).unwrap();
    authority.set_nickname(&setup_secret(90), "春风").unwrap();
    let refreshed = authority.refresh(&setup_secret(90)).unwrap();
    let pairing = authority.pairing_ticket(&setup_secret(90)).unwrap();
    let root = SigningKey::from_bytes(&[41; 32]);
    let node = SigningKey::from_bytes(&[43; 32]);
    let generation = Generation {
        number: 2,
        ..authority.signing.generation
    };
    let second_certificate = URL_SAFE_NO_PAD.encode(generation.certify(&root).unwrap());
    let mut trusted = TrustStore::default();
    trusted
        .accept(authority.signing.generation, authority.environment.now())
        .unwrap();
    let ticket = Ticket::verify(
        &URL_SAFE_NO_PAD.decode(&session.ticket).unwrap(),
        &trusted,
        authority.environment.now(),
    )
    .unwrap();
    let pickup = PairingTicket::verify(
        &URL_SAFE_NO_PAD.decode(&pairing.ticket).unwrap(),
        &trusted,
        authority.environment.now(),
    )
    .unwrap();
    assert_eq!(pickup.account, ticket.account);
    assert_eq!(pickup.credential, ticket.credential);
    let noncanonical = |domain: &[u8], mut payload: Vec<u8>| {
        payload.splice(1..2, [24, 1]);
        URL_SAFE_NO_PAD.encode(trust::sign(domain, &payload, &authority.signing.key))
    };
    let descriptor = serde_json::to_vec(&serde_json::json!({
        "version":2,"platform":"native","node_key":URL_SAFE_NO_PAD.encode(node.verifying_key().to_bytes()),
        "node_id":URL_SAFE_NO_PAD.encode(Sha256::new().chain_update(b"windshare/node-identity/v1\0").chain_update(node.verifying_key().to_bytes()).finalize()),
        "relay_endpoint":"wss://node.example/v2/ws","services":{"relay":true,"stun":false},
        "stun":[],"zone":"global","region":"test","public_capacity_bytes_per_second":1_000_000,
        "classes":["owner","priority","standard","lowest"],"issued_at":authority.environment.now(),
        "expires_at":authority.environment.now()+300,"public_relay":{"state":"enabled","anonymous":true}
    })).unwrap();
    let signed = trust::sign(b"windshare/node-descriptor/v2\0", &descriptor, &node);
    let data = serde_json::to_vec_pretty(&serde_json::json!({
        "now":authority.environment.now(),
        "root":URL_SAFE_NO_PAD.encode(authority.signing.generation.issuer),
        "session":session,"refreshed":refreshed,"pairing":pairing,
        "next_certificate":second_certificate,
        "noncanonical_ticket":noncanonical(b"windshare/account-ticket/v1\0", ticket.encode()),
        "noncanonical_pairing_ticket":noncanonical(b"windshare/pairing-ticket/v1\0", pickup.encode()),
        "node_key":URL_SAFE_NO_PAD.encode(node.verifying_key().to_bytes()),
        "descriptor":{"version":2,"descriptor":URL_SAFE_NO_PAD.encode(&descriptor),"signature":URL_SAFE_NO_PAD.encode(&signed[descriptor.len()..])}
    })).unwrap();
    let path = manifest_dir().join("../../../testdata/network/authority.json");
    if std::env::var("UPDATE_AUTHORITY_VECTORS").as_deref() == Ok("1") {
        std::fs::write(&path, &data).unwrap();
    }
    assert_eq!(
        std::fs::read(path).unwrap(),
        data,
        "refresh with UPDATE_AUTHORITY_VECTORS=1"
    );
}

#[test]
fn email_requires_delivered_secret_and_password_setup_keeps_account_identity() {
    let mut authority = fixture();
    let mut settings = authority.settings().unwrap();
    settings.registration = RegistrationPolicy::Email;
    save(&mut authority.store, "settings", &settings).unwrap();
    let request = registration(7);
    assert!(authority.register("source", request.clone()).is_err());
    let (challenge, secret) = authority
        .deliver_email(
            "source",
            registration_email(&request),
            &Mailbox::parse("alice@qq.com").unwrap(),
        )
        .unwrap();
    let mut proof = request.clone();
    proof.answer(challenge.id, "anything".into());
    assert!(authority.register("source", proof.clone()).is_err());
    proof.change_solution(secret);
    let session = authority.register("source", proof).unwrap();
    assert_eq!(session.profile.email.as_deref(), Some("alice@qq.com"));
    // A device may lose the final local write after its code has been consumed.
    for policy in [RegistrationPolicy::Email, RegistrationPolicy::Automatic] {
        settings.registration = policy;
        save(&mut authority.store, "settings", &settings).unwrap();
        let result =
            authority.prepare_email("source", registration_email(&request), "other@qq.com", &[]);
        let Err(error) = result else {
            panic!("issued setup prepared another delivery");
        };
        assert!(matches!(
            error.downcast_ref::<Fault>(),
            Some(Fault::RegistrationIssued)
        ));
    }
    let resumed = authority.refresh(request.client_secret()).unwrap();
    assert_eq!(resumed.credential, session.credential);
    assert_eq!(resumed.account, session.account);
    let verifier = test_verifier("correct horse battery");
    let updated = authority
        .set_password("source", request.client_secret(), "Alice", &verifier)
        .unwrap();
    assert_eq!(updated.account, session.account);
    let sibling = authority.login("source", "alice", &verifier).unwrap();
    assert_eq!(sibling.account, session.account);
    assert_ne!(sibling.credential, session.credential);
}

#[test]
fn delivery_order_tracks_provider_acceptance_across_registration_proof_pruning() {
    let mut authority = fixture();
    let mut settings = authority.settings().unwrap();
    settings.registration = RegistrationPolicy::Email;
    save(&mut authority.store, "settings", &settings).unwrap();
    let request = registration(7);
    let prepare = |authority: &mut Authority<Memory, Clock>| {
        let (_, delivery) = authority
            .prepare_email("source", registration_email(&request), "alice@qq.com", &[])
            .unwrap();
        delivery
    };
    let slow = prepare(&mut authority);
    authority.environment.now += 1;
    let fast = prepare(&mut authority);
    let now = authority.environment.now;
    let first = fast.accepted(&mut authority.store, now).unwrap();
    let last = slow.accepted(&mut authority.store, now).unwrap();
    assert!(last.expires_at < first.expires_at);
    assert!(last.delivery_revision.unwrap() > first.delivery_revision.unwrap());

    authority.environment.now = first.expires_at;
    let fresh = prepare(&mut authority)
        .accepted(&mut authority.store, first.expires_at)
        .unwrap();
    assert!(fresh.delivery_revision.unwrap() > last.delivery_revision.unwrap());
}

#[test]
fn mistyped_registration_email_code_keeps_its_challenge_until_attempts_run_out() {
    let mut authority = fixture();
    let mut settings = authority.settings().unwrap();
    settings.registration = RegistrationPolicy::Email;
    save(&mut authority.store, "settings", &settings).unwrap();
    let address = Mailbox::parse("alice@qq.com").unwrap();
    let mut proof = registration(8);
    let (delivered, code) = authority
        .deliver_email("source", registration_email(&proof), &address)
        .unwrap();
    proof.answer(delivered.id.clone(), "mistyped".into());
    let prompt = |authority: &mut Authority<Memory, Clock>, proof: &Registration| match authority
        .register("source", proof.clone())
        .unwrap_err()
        .downcast::<Fault>()
        .unwrap()
    {
        Fault::Verification { challenge } => challenge,
        other => panic!("expected a verification prompt, got {other:?}"),
    };
    assert!(
        delivered
            .delivery_revision
            .is_some_and(|revision| revision > 0)
    );
    // A typo answers with the delivered challenge itself (same id, mode and original
    // expiry), so every client keeps it. Each attempt still counts and persists.
    for _ in 0..4 {
        authority.environment.now += 10;
        assert_eq!(prompt(&mut authority, &proof), delivered);
    }
    // The 5th wrong code uses the challenge up: back to the id-less email prompt.
    let used = prompt(&mut authority, &proof);
    assert!(used.delivery_revision.is_none());
    assert!(used.id.is_empty() && used.mode == RegistrationMode::Email);
    proof.change_solution(code);
    assert_eq!(prompt(&mut authority, &proof).id, "");

    // Unknown ids and expired challenges keep the id-less prompt too.
    let (delivered, code) = authority
        .deliver_email("source", registration_email(&proof), &address)
        .unwrap();
    proof.answer("unknown".into(), "mistyped".into());
    assert_eq!(prompt(&mut authority, &proof).id, "");
    proof.answer(delivered.id.clone(), "mistyped".into());
    assert_eq!(prompt(&mut authority, &proof), delivered);
    proof.change_solution(code);
    let session = authority.register("source", proof.clone()).unwrap();
    assert_eq!(session.profile.email.as_deref(), Some("alice@qq.com"));

    proof = registration(9);
    let (delivered, _) = authority
        .deliver_email("other-source", registration_email(&proof), &address)
        .unwrap();
    proof.answer(delivered.id.clone(), "mistyped".into());
    authority.environment.now = delivered.expires_at;
    let expired = authority
        .register("other-source", proof)
        .unwrap_err()
        .downcast::<Fault>()
        .unwrap();
    assert!(matches!(expired, Fault::Verification { challenge } if challenge.id.is_empty()));
}

#[test]
fn the_last_work_registration_reuses_its_challenge_and_creates_a_profile_without_email() {
    let mut authority = fixture();
    let settings = Settings {
        pow_bits: 4,
        ..Settings::default()
    };
    save(&mut authority.store, "settings", &settings).unwrap();
    save(&mut authority.store, "account-count", &3_999u64).unwrap();
    let mut request = registration(9);
    let pending = |error: anyhow::Error| match error.downcast::<Fault>().unwrap() {
        Fault::Verification { challenge } => challenge,
        other => panic!("expected a work challenge, got {other}"),
    };
    let challenge = pending(authority.register("source", request.clone()).unwrap_err());
    let retried = pending(authority.register("source", request.clone()).unwrap_err());
    assert_eq!(challenge.id, retried.id);
    assert_eq!(challenge.mode, RegistrationMode::ProofOfWork);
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
    request.answer(challenge.id, solution);
    let registered = authority.register("source", request).unwrap();
    assert_eq!(registered.profile, Profile::default());
    assert_eq!(authority.account_count().unwrap(), 4_000);
}
