use super::{
    tests::{client, get, pair, post},
    *,
};
use crate::node::access::{
    AuthorityState, Authorization, Bearer, Policy, Refusal, RefusalReason, TrustedIssuer,
};
use ed25519_dalek::SigningKey;
use windshare_relay_access::{
    Attribution, Credential, CredentialState,
    device_login::{Approval, Invitation},
    entitlement::Entitlement,
    trust::Generation,
    usage::NodePolicy,
};
use windshare_relay_console::{credentials::MAX_ACCOUNT_CREDENTIALS, text_id};
use windshare_relay_core::{access::RegistrationDecision, identifiers::ShareId};

const ACCOUNT: [u8; 16] = [7; 16];

fn open_console(
    endpoint: &Endpoint,
    db: &Database,
    identity: &Identity,
    generation: Generation,
    root: &SigningKey,
) -> Console {
    let access = Service::default();
    let service = crate::node::usage::Authority {
        url: "https://service.example".into(),
        issuer: text_id(&generation.issuer),
    };
    access
        .configure(Policy {
            trusted_issuers: vec![TrustedIssuer {
                root: service.issuer.clone(),
                certificate: text_id(&generation.certify(root).unwrap()),
            }],
            ..Policy::default()
        })
        .unwrap();
    access.set_controller(Some(generation.issuer));
    access
        .apply_authority(AuthorityState {
            generation,
            policy: Some(NodePolicy {
                version: 1,
                admission: windshare_relay_access::usage::Admission::Accepting,
                anonymous: false,
            }),
        })
        .unwrap();
    let console = Console::open(endpoint, db, access.clone(), identity, Some(service))
        .unwrap()
        .unwrap();
    let page = |now| console.login_page(&access.public_access(now).unwrap());
    assert!(page(10).is_none());
    access.observe_device_login(generation.issuer, true);
    assert_eq!(page(10).as_deref(), Some("https://service.example/device"));
    assert!(page(generation.expires_at).is_none());
    console
}

fn admitted_as(console: &Console, share: ShareId, key: &Bearer, account: Attribution) -> bool {
    matches!(
        console.0.access.authorize(share, Some(key), 11),
        Authorization::Granted { attribution, .. } if attribution == account
    )
}

fn authority() -> (SigningKey, SigningKey, Generation) {
    let signing = SigningKey::from_bytes(&[42; 32]);
    let root = SigningKey::from_bytes(&[41; 32]);
    let generation = Generation {
        issuer: root.verifying_key().to_bytes(),
        key: signing.verifying_key().to_bytes(),
        number: 1,
        not_before: 0,
        expires_at: 3600,
    };
    (signing, root, generation)
}

struct AccountEnrollment {
    id: [u8; 16],
    approval: Value,
    claim: Value,
}

fn request_account_device(
    console: &Console,
    signing: &SigningKey,
    generation: Generation,
    secret: [u8; 32],
) -> AccountEnrollment {
    let req = post(
        console,
        "/api/enrollments",
        &json!({"device_name":"Laptop","claim_digest":text_id(&Digest::of(&secret).0)}),
        "",
    );
    let invite = Invitation::verify(
        req.body["account_invitation"].as_str().unwrap(),
        generation.issuer,
        100,
    )
    .unwrap();
    let grant = Approval {
        node: invite.node,
        issuer: generation.issuer,
        enrollment: invite.enrollment,
        account: ACCOUNT,
        expires_ms: invite.expires_ms,
        entitlement: Entitlement {
            version: 1,
            day: 0,
            valid_until: 300,
            remaining_bytes: 100,
            remaining_priority_seconds: 600,
        },
    };
    AccountEnrollment {
        id: invite.enrollment,
        approval: json!({"approval": grant.issue(signing).unwrap()}),
        claim: json!({"enrollment_id":req.body["enrollment_id"], "claim_secret":text_id(&secret)}),
    }
}

#[test]
fn service_approval_installs_an_account_key_and_node_revocation_survives_restart() {
    let dir = tempfile::tempdir().unwrap();
    let endpoint = Endpoint::parse("wss://relay.example/v2/ws").unwrap();
    let db = Database::open(&dir.path().join("node.sqlite"), endpoint.identity).unwrap();
    let identity = Identity::generate().unwrap();
    let (signing, root, generation) = authority();
    let setup = || open_console(&endpoint, &db, &identity, generation, &root);
    let console = setup();
    let device = request_account_device(&console, &signing, generation, [9; 32]);
    for _ in 0..2 {
        assert_eq!(
            post(&console, "/api/enrollments/account", &device.approval, "").status,
            StatusCode::OK
        );
    }
    let claimed = post(&console, "/api/enrollments/claim", &device.claim, "");
    assert_eq!(claimed.body["role"], "account");
    let key = Bearer::new(claimed.body["access_key"].as_str().unwrap());
    assert_eq!(
        post(&console, "/api/enrollments/installed", &device.claim, "").status,
        StatusCode::OK
    );
    let attribution = Attribution::Account {
        issuer: generation.issuer,
        account: ACCOUNT,
        credential: device.id,
    };
    let share = ShareId::new([1; 12]).unwrap();
    assert!(admitted_as(&console, share, &key, attribution));
    drop(console);
    let restored = setup();
    assert!(admitted_as(&restored, share, &key, attribution));
    let admin = restored
        .dispatch(
            &Method::POST,
            "/api/initialize",
            &json!({"token":identity.initialization_token(),"password":"owner-only-password"}),
            client(""),
            11000,
            None,
        )
        .unwrap()
        .cookie
        .unwrap();
    restored
        .dispatch(
            &Method::POST,
            "/api/credentials/revoke",
            &json!({"credential_id":text_id(&device.id)}),
            client(&admin),
            11000,
            None,
        )
        .unwrap();
    assert!(!restored.0.access.allowed(share, attribution));
    drop(restored);
    assert!(matches!(
        setup().0.access.authorize(share, Some(&key), 12),
        Authorization::Refused(Refusal {
            decision: RegistrationDecision::Denied,
            reason: RefusalReason::CredentialInactive,
        })
    ));
}

#[test]
fn stale_owner_approval_reports_the_account_binding_through_installation() {
    let dir = tempfile::tempdir().unwrap();
    let endpoint = Endpoint::parse("wss://relay.example/v2/ws").unwrap();
    let db = Database::open(&dir.path().join("node.sqlite"), endpoint.identity).unwrap();
    let (signing, root, generation) = authority();
    let console = open_console(
        &endpoint,
        &db,
        &Identity::generate().unwrap(),
        generation,
        &root,
    );
    let admin = sessions::sign_in(&console.lock_db().unwrap(), 100)
        .unwrap()
        .cookie
        .unwrap();
    let device = request_account_device(&console, &signing, generation, [5; 32]);
    let pending = get(&console, "/api/enrollments", &admin);
    let stale = &pending.body["enrollments"][0];
    let expect_conflict = || {
        let reply = post(&console, "/api/enrollments/approve", stale, &admin);
        assert_eq!(reply.status, StatusCode::CONFLICT);
        assert_eq!(reply.body["error"], "already_approved_by_account");
    };

    let account = || post(&console, "/api/enrollments/account", &device.approval, "");
    assert_eq!(account().status, StatusCode::OK);
    expect_conflict();
    let claim = post(&console, "/api/enrollments/claim", &device.claim, "");
    assert_eq!(claim.body["role"], "account");
    expect_conflict();
    assert_eq!(account().status, StatusCode::OK);
    assert_eq!(
        post(&console, "/api/enrollments/installed", &device.claim, "").status,
        StatusCode::OK
    );
    expect_conflict();
    let inventory = get(&console, "/api/credentials", &admin);
    assert_eq!(
        inventory.body["usage"],
        json!({"issued": 1, "account_bound": 1})
    );
    assert_eq!(inventory.body["credentials"][0]["source"], "account_device");
}

fn seed_account_devices(console: &Console, generation: Generation, count: usize) {
    // Seed in one transaction so a boundary test does not need hundreds of signed approvals.
    let mut db = console.lock_db().unwrap();
    let tx = db.transaction().unwrap();
    for i in 0..count {
        let id = (i as u128).to_le_bytes();
        database::save_key(
            &tx,
            &Credential {
                source: windshare_relay_access::CredentialSource::AccountDevice,
                id,
                principal: ACCOUNT,
                name: "Existing device".into(),
                digest: Digest::of(&id),
                created_at: 1,
                last_used_at: None,
                state: CredentialState::Active,
            },
        )
        .unwrap();
        tx.execute(
            "INSERT INTO console_account_bindings(credential,issuer,account) VALUES(?1,?2,?3)",
            rusqlite::params![
                id.as_slice(),
                generation.issuer.as_slice(),
                ACCOUNT.as_slice()
            ],
        )
        .unwrap();
    }
    tx.commit().unwrap();
    let keys = database::keys(&db).unwrap();
    drop(db);
    console.0.access.restore_devices(keys);
}

#[test]
fn account_devices_leave_room_for_owner_pairing_and_service_keys() {
    let dir = tempfile::tempdir().unwrap();
    let endpoint = Endpoint::parse("wss://relay.example/v2/ws").unwrap();
    let db = Database::open(&dir.path().join("node.sqlite"), endpoint.identity).unwrap();
    let (signing, root, generation) = authority();
    let console = open_console(
        &endpoint,
        &db,
        &Identity::generate().unwrap(),
        generation,
        &root,
    );
    seed_account_devices(&console, generation, MAX_ACCOUNT_CREDENTIALS - 1);
    let admin = sessions::sign_in(&console.lock_db().unwrap(), 100)
        .unwrap()
        .cookie
        .unwrap();
    let issue_key = || {
        post(
            &console,
            "/api/credentials",
            &json!({"name": "automation"}),
            &admin,
        )
    };
    let request = |n| request_account_device(&console, &signing, generation, [n; 32]);
    let approve = |device: &AccountEnrollment| {
        post(&console, "/api/enrollments/account", &device.approval, "")
    };
    let install = |device: &AccountEnrollment| {
        post(&console, "/api/enrollments/installed", &device.claim, "")
    };
    let at_capacity = |reply: Reply| {
        assert_eq!(reply.status, StatusCode::TOO_MANY_REQUESTS);
        assert_eq!(reply.body["error"], "account_credential_capacity");
    };

    // A manual key must leave the last account slot available.
    assert_eq!(issue_key().status, StatusCode::CREATED);
    let first = request(1);
    let second = request(2);
    for device in [&first, &second] {
        assert_eq!(approve(device).status, StatusCode::OK);
        assert_eq!(
            post(&console, "/api/enrollments/claim", &device.claim, "").status,
            StatusCode::OK
        );
    }
    assert_eq!(install(&first).status, StatusCode::OK);
    assert_eq!(approve(&first).status, StatusCode::OK);
    assert_eq!(install(&first).status, StatusCode::OK);
    at_capacity(install(&second));
    let blocked = request(3);
    at_capacity(approve(&blocked));
    let pending = get(&console, "/api/enrollments", &admin);
    assert_eq!(
        pending.body["enrollments"][0]["enrollment_id"],
        text_id(&blocked.id)
    );
    let waiting = post(&console, "/api/enrollments/claim", &blocked.claim, "");
    assert_eq!(waiting.status, StatusCode::ACCEPTED);
    assert_eq!(waiting.body["error"], "authorization_pending");
    assert_eq!(waiting.body["last_approval_limit"], "account");
    at_capacity(approve(&blocked));
    let owner = || {
        post(
            &console,
            "/api/enrollments/approve",
            &pending.body["enrollments"][0],
            &admin,
        )
    };
    assert_eq!(owner().status, StatusCode::OK);
    assert_eq!(owner().status, StatusCode::OK);
    assert_eq!(approve(&blocked).status, StatusCode::FORBIDDEN);
    let claimed = console
        .dispatch(
            &Method::POST,
            "/api/enrollments/claim",
            &blocked.claim,
            client(""),
            100 + windshare_relay_access::POLL_INTERVAL_MS,
            None,
        )
        .unwrap();
    assert_eq!(claimed.body["role"], "owner");
    assert_eq!(owner().status, StatusCode::OK);

    pair(&console, &admin, [4; 32]);
    assert_eq!(issue_key().status, StatusCode::CREATED);
    check_reserved_inventory(&console, &admin);
    let revoked = post(
        &console,
        "/api/credentials/revoke",
        &json!({"credential_id": text_id(&first.id)}),
        &admin,
    );
    assert_eq!(revoked.status, StatusCode::OK);
    assert_eq!(
        revoked.body["usage"]["account_bound"],
        MAX_ACCOUNT_CREDENTIALS - 1
    );
    assert_eq!(revoked.body["usage"]["issued"], MAX_ACCOUNT_CREDENTIALS + 2);
    let history = get(&console, "/api/credentials/revoked", &admin);
    assert_eq!(history.body["credentials"][0]["source"], "account_device");
    assert_eq!(install(&second).status, StatusCode::OK);
}

#[test]
fn account_slot_can_be_released_through_a_configured_copy() {
    let dir = tempfile::tempdir().unwrap();
    let endpoint = Endpoint::parse("wss://relay.example/v2/ws").unwrap();
    let db = Database::open(&dir.path().join("node.sqlite"), endpoint.identity).unwrap();
    let (signing, root, generation) = authority();
    let identity = Identity::generate().unwrap();
    let open = || open_console(&endpoint, &db, &identity, generation, &root);
    let console = open();
    seed_account_devices(&console, generation, MAX_ACCOUNT_CREDENTIALS);
    let admin = sessions::sign_in(&console.lock_db().unwrap(), 100)
        .unwrap()
        .cookie
        .unwrap();
    let original = 1u128.to_le_bytes();
    let mut copy = console.0.access.credential_by_id(original).unwrap();
    copy.id = [91; 16];
    copy.name = "Configuration copy".into();
    let policy: Policy = serde_json::from_value(json!({
        "trusted_issuers": [{
            "root": text_id(&generation.issuer),
            "certificate": text_id(&generation.certify(&root).unwrap()),
        }],
        "credentials": [copy],
    }))
    .unwrap();
    console.0.access.configure(policy.clone()).unwrap();
    let pending = request_account_device(&console, &signing, generation, [2; 32]);
    let approve = || post(&console, "/api/enrollments/account", &pending.approval, "");
    assert_eq!(approve().body["error"], "account_credential_capacity");

    let list = get(&console, "/api/credentials", &admin);
    let entries = list.body["credentials"].as_array().unwrap();
    assert_eq!(entries.len(), MAX_ACCOUNT_CREDENTIALS);
    let row = entries
        .iter()
        .find(|row| row["credential_id"] == text_id(&original))
        .unwrap();
    assert_eq!(row["source"], "account_device");
    assert_eq!(row["name"], "Existing device");
    let reply = post(
        &console,
        "/api/credentials/revoke",
        &json!({"credential_id":row["credential_id"]}),
        &admin,
    );
    assert_eq!(reply.status, StatusCode::OK);
    assert_eq!(
        reply.body["usage"]["account_bound"],
        MAX_ACCOUNT_CREDENTIALS - 1
    );
    assert_eq!(approve().status, StatusCode::OK);
    drop(console);

    let restored = open();
    restored.0.access.configure(policy).unwrap();
    let history = get(&restored, "/api/credentials/revoked", &admin);
    let rows = history.body["credentials"].as_array().unwrap();
    assert_eq!(rows.len(), 1);
    assert_eq!(rows[0]["credential_id"], text_id(&original));
    assert_eq!(rows[0]["source"], "account_device");
    assert!(matches!(
        restored.0.access.credential_by_id(copy.id).unwrap().state,
        CredentialState::Revoked { .. }
    ));
}

fn check_reserved_inventory(console: &Console, admin: &str) {
    let inventory = get(console, "/api/credentials", admin);
    let entries = inventory.body["credentials"].as_array().unwrap();
    let count = |source: &str| entries.iter().filter(|row| row["source"] == source).count();
    assert_eq!(
        inventory.body["limits"]["account_bound"],
        MAX_ACCOUNT_CREDENTIALS
    );
    assert_eq!(
        inventory.body["usage"]["account_bound"],
        MAX_ACCOUNT_CREDENTIALS
    );
    assert_eq!(
        inventory.body["usage"]["issued"],
        MAX_ACCOUNT_CREDENTIALS + 3
    );
    assert_eq!(count("account_device"), MAX_ACCOUNT_CREDENTIALS);
    assert_eq!(count("owner_device"), 1);
    assert_eq!(count("service_key"), 2);
}
