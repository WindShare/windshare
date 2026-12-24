use super::*;
use crate::node::access::{Authorization, Bearer, Policy};
use std::path::Path;
use windshare_relay_access::{Credential, CredentialSource, CredentialState};
use windshare_relay_console::{
    ADMIN_SESSION_LIFETIME_MS, MAX_ACTIVE_CREDENTIALS, credentials::CREDENTIAL_HISTORY_PAGE_SIZE,
    text_id,
};
use windshare_relay_core::identifiers::ShareId;

pub(super) const LOCAL_SOURCE: ClientSource =
    ClientSource::Resolved(std::net::IpAddr::V4(std::net::Ipv4Addr::LOCALHOST));

pub(super) fn client(session: &str) -> Client<'_> {
    Client {
        session,
        source: &LOCAL_SOURCE,
    }
}

impl Console {
    pub(super) fn dispatch(
        &self,
        method: &Method,
        path: &str,
        body: &Value,
        client: Client<'_>,
        now: u64,
        node: Option<&crate::node::Runtime>,
    ) -> Result<Reply> {
        match Route::new(method.clone(), path.parse()?) {
            Route::Password(action) => {
                let caller = tokio_util::sync::CancellationToken::new();
                let input = passwords::PasswordInput {
                    body,
                    session: client.session,
                    source: client.source,
                    caller: &caller,
                };
                self.password_request(action, &input, || Ok(now))
            }
            Route::Direct(method, uri) => self.direct(&method, &uri, body, client, now, node),
        }
    }
}

pub(super) fn open(path: &Path, identity: &Identity, policy: &Policy) -> Console {
    let endpoint = Endpoint::parse("wss://node.example/v2/ws").unwrap();
    let db = Database::open(path, endpoint.identity).unwrap();
    let access = Service::default();
    access.configure(policy.clone()).unwrap();
    Console::open(&endpoint, &db, access, identity, None)
        .unwrap()
        .unwrap()
}

pub(super) fn get(console: &Console, path: &str, session: &str) -> Reply {
    console
        .dispatch(&Method::GET, path, &json!({}), client(session), 100, None)
        .unwrap()
}

pub(super) fn post(console: &Console, path: &str, body: &Value, session: &str) -> Reply {
    console
        .dispatch(&Method::POST, path, body, client(session), 100, None)
        .unwrap()
}

fn revoke(console: &Console, session: &str, id: [u8; 16]) -> StatusCode {
    post(
        console,
        "/api/credentials/revoke",
        &json!({"credential_id":text_id(&id)}),
        session,
    )
    .status
}

pub(super) fn pair(console: &Console, session: &str, secret: [u8; 32]) -> String {
    let req = post(
        console,
        "/api/enrollments",
        &json!({
            "device_name":"Laptop","claim_digest":text_id(&Digest::of(&secret).0)
        }),
        "",
    );
    let approve = post(console, "/api/enrollments/approve", &req.body, session);
    assert_eq!(approve.status, StatusCode::OK);
    let claim = json!({"enrollment_id":req.body["enrollment_id"],"claim_secret":text_id(&secret)});
    let credential = post(console, "/api/enrollments/claim", &claim, "");
    assert_eq!(credential.body["role"], "owner");
    let key = credential.body["access_key"].as_str().unwrap();
    assert!(!admitted(console, key));
    let install = || post(console, "/api/enrollments/installed", &claim, "").status;
    assert_eq!(install(), StatusCode::OK);
    assert!(admitted(console, key));
    let changes = console.0.access.changes();
    assert_eq!(install(), StatusCode::OK);
    assert!(!changes.has_changed().unwrap());
    key.to_owned()
}

fn admitted(console: &Console, secret: &str) -> bool {
    matches!(
        console.0.access.authorize(
            ShareId::new([1; 12]).unwrap(),
            Some(&Bearer::new(secret)),
            100
        ),
        Authorization::Granted { .. }
    )
}

fn check_full_inventory(console: &Console, session: &str, identity: &Identity) {
    let read = |path: &str| get(console, path, session);
    let active = read("/api/credentials");
    assert_eq!(active.body["usage"]["issued"], MAX_ACTIVE_CREDENTIALS);
    assert_eq!(active.body["usage"]["account_bound"], 0);
    let active = active.body["credentials"].as_array().unwrap();
    assert_eq!(active.len(), MAX_ACTIVE_CREDENTIALS);
    assert!(active.iter().all(|entry| entry["revoked_at"].is_null()));
    // A configuration copy must leave the issued key identifiable in the console.
    // The built-in owner credential uses no slot.
    let copied = console
        .0
        .access
        .credential_by_id(2u128.to_le_bytes())
        .unwrap();
    let mut policy: Policy = serde_json::from_value(json!({"credentials": [copied]})).unwrap();
    policy.credentials.push(identity.owner());
    console.0.access.configure(policy).unwrap();
    let merged = read("/api/credentials");
    assert_eq!(merged.body["usage"]["issued"], MAX_ACTIVE_CREDENTIALS);
    let rows = merged.body["credentials"].as_array().unwrap();
    assert_eq!(rows.len(), MAX_ACTIVE_CREDENTIALS + 1);
    assert!(rows.iter().any(|row| row["source"] == "node_owner"));
    assert!(rows.iter().any(|row| {
        row["credential_id"] == text_id(&copied.id) && row["source"] == "service_key"
    }));
    let page = read("/api/credentials/revoked");
    assert_eq!(page.status, StatusCode::OK);
    let history = page.body["credentials"].as_array().unwrap();
    assert_eq!(history.len(), CREDENTIAL_HISTORY_PAGE_SIZE);
    assert!(history.iter().all(|entry| entry["revoked_at"] == 2));
    let cursor = page.body["next_cursor"].as_str().unwrap();
    let next = read(&format!("/api/credentials/revoked?after={cursor}"));
    let older = next.body["credentials"].as_array().unwrap();
    assert_eq!(older.len(), 1);
    assert_eq!(older[0]["revoked_at"], 1);
    assert!(next.body["next_cursor"].is_null());
    assert_eq!(
        read("/api/credentials/revoked?after=invalid").status,
        StatusCode::BAD_REQUEST
    );
}

#[test]
fn revoking_a_credential_makes_room_for_a_new_device() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("node.sqlite");
    let identity = Identity::generate().unwrap();
    let console = open(&path, &identity, &Policy::default());
    let setup = json!({"token":identity.initialization_token(),"password":"development-password"});
    let session = post(&console, "/api/initialize", &setup, "")
        .cookie
        .unwrap();
    {
        let mut db = console.0.db.lock().unwrap();
        let tx = db.transaction().unwrap();
        for i in 0..=MAX_ACTIVE_CREDENTIALS + CREDENTIAL_HISTORY_PAGE_SIZE {
            let state = match i.cmp(&MAX_ACTIVE_CREDENTIALS) {
                std::cmp::Ordering::Less => CredentialState::Active,
                std::cmp::Ordering::Equal => CredentialState::Revoked { at: 1 },
                std::cmp::Ordering::Greater => CredentialState::Revoked { at: 2 },
            };
            database::save_key(
                &tx,
                &Credential {
                    source: CredentialSource::ServiceKey,
                    id: (i as u128).to_le_bytes(),
                    principal: [4; 16],
                    name: "Existing key".into(),
                    digest: Digest::of(i.to_string().as_bytes()),
                    created_at: 1,
                    last_used_at: None,
                    state,
                },
            )
            .unwrap();
        }
        let keys = database::keys(&tx).unwrap();
        tx.commit().unwrap();
        drop(db);
        console.0.access.restore_devices(keys);
    }
    check_full_inventory(&console, &session, &identity);
    let create = |name| {
        post(
            &console,
            "/api/credentials",
            &json!({"name": name}),
            &session,
        )
    };
    assert_eq!(
        create("Over capacity").status,
        StatusCode::TOO_MANY_REQUESTS
    );
    let secret = [27; 32];
    let req = post(
        &console,
        "/api/enrollments",
        &json!({"device_name": "Tablet", "claim_digest": text_id(&Digest::of(&secret).0)}),
        "",
    );
    let claim =
        json!({"enrollment_id": req.body["enrollment_id"], "claim_secret": text_id(&secret)});
    let denied = post(&console, "/api/enrollments/approve", &req.body, &session);
    assert_eq!(denied.body["error"], "credential_capacity");
    let waiting = post(&console, "/api/enrollments/claim", &claim, "");
    assert_eq!(waiting.status, StatusCode::ACCEPTED);
    assert_eq!(waiting.body["error"], "authorization_pending");
    assert_eq!(waiting.body["last_approval_limit"], "node");

    let id = 2u128.to_le_bytes();
    assert!(admitted(&console, "2"));
    assert_eq!(revoke(&console, &session, id), StatusCode::OK);
    assert!(!admitted(&console, "2"));
    let history = get(&console, "/api/credentials/revoked", &session);
    assert_eq!(history.body["credentials"][0]["source"], "service_key");
    let changes = console.0.access.changes();
    assert_eq!(revoke(&console, &session, id), StatusCode::OK);
    assert!(!changes.has_changed().unwrap());
    assert_eq!(
        post(&console, "/api/enrollments/approve", &req.body, &session).status,
        StatusCode::OK
    );
    pair(&console, &session, [25; 32]);
    assert_eq!(
        create("Over capacity again").status,
        StatusCode::TOO_MANY_REQUESTS
    );
}

#[test]
fn revocation_survives_reload_and_restart_without_affecting_other_owner_devices() {
    let dir = tempfile::tempdir().unwrap();
    let db = dir.path().join("node.sqlite");
    let identity = Identity::generate().unwrap();
    let configured = Credential {
        source: CredentialSource::Configuration,
        id: [3; 16],
        principal: [4; 16],
        name: "Configured".into(),
        digest: Digest::of(b"configured-key"),
        created_at: 1,
        last_used_at: None,
        state: CredentialState::Active,
    };
    let mut policy = Policy {
        anonymous: false,
        owner_principals: vec![identity.owner().principal],
        credentials: vec![configured.clone()],
        ..Policy::default()
    };
    let console = open(&db, &identity, &policy);
    let setup = json!({"token":identity.initialization_token(),"password":"development-password"});
    let session = post(&console, "/api/initialize", &setup, "")
        .cookie
        .unwrap();
    assert_eq!(
        post(&console, "/api/initialize", &setup, "").status,
        StatusCode::FORBIDDEN
    );
    let first = pair(&console, &session, [1; 32]);
    let second = pair(&console, &session, [2; 32]);
    let inventory = console.0.access.active_credentials();
    assert!(
        inventory
            .iter()
            .any(|entry| entry.id == configured.id
                && entry.source == CredentialSource::Configuration)
    );
    let device = |key: &str| {
        inventory
            .iter()
            .find(|c| c.digest == Digest::of(key.as_bytes()))
            .unwrap()
    };
    assert_eq!(device(&first).source, CredentialSource::OwnerDevice);
    assert_eq!(device(&first).principal, identity.owner().principal);
    assert_eq!(device(&second).principal, device(&first).principal);
    assert_ne!(device(&second).id, device(&first).id);
    let manual = post(
        &console,
        "/api/credentials",
        &json!({"name":"automation"}),
        &session,
    );
    assert_eq!(manual.status, StatusCode::CREATED);
    assert_eq!(manual.body["role"], "service");
    let another = post(
        &console,
        "/api/credentials",
        &json!({"name":"second"}),
        &session,
    );
    assert_ne!(
        manual.body["credential"]["principal_id"],
        another.body["credential"]["principal_id"]
    );
    assert_ne!(
        manual.body["credential"]["principal_id"],
        text_id(&device(&first).principal)
    );
    for id in [device(&first).id, configured.id] {
        assert_eq!(revoke(&console, &session, id), StatusCode::OK);
    }
    policy.credentials[0].id = [7; 16];
    console.0.access.configure(policy.clone()).unwrap();
    assert!(!admitted(&console, "configured-key"));
    drop(console);
    let restored = open(&db, &identity, &policy);
    assert!(!admitted(&restored, &first));
    assert!(!admitted(&restored, "configured-key"));
    assert!(admitted(&restored, &second));
    assert!(admitted(
        &restored,
        manual.body["access_key"].as_str().unwrap()
    ));
}

#[test]
fn password_change_rotates_sessions_and_advertises_capability() {
    let dir = tempfile::tempdir().unwrap();
    let db = dir.path().join("node.sqlite");
    let identity = Identity::generate().unwrap();
    let console = open(&db, &identity, &Policy::default());
    let setup =
        json!({"token":identity.initialization_token(),"password":"initial-owner-password"});
    let first = post(&console, "/api/initialize", &setup, "")
        .cookie
        .unwrap();
    let second = post(
        &console,
        "/api/login",
        &json!({"password":"initial-owner-password"}),
        "",
    )
    .cookie
    .unwrap();
    let session_info = get(&console, "/api/session", &first);
    assert_eq!(session_info.body["capabilities"]["password_change"], true);
    assert_eq!(
        post(
            &console,
            "/api/password",
            &json!({"current_password":"wrong-password","new_password":"rotated-owner-password"}),
            &first,
        )
        .status,
        StatusCode::FORBIDDEN
    );
    assert_eq!(
        post(
            &console,
            "/api/password",
            &json!({"current_password":"initial-owner-password","new_password":"short"}),
            &first,
        )
        .status,
        StatusCode::BAD_REQUEST
    );
    let changed = post(
        &console,
        "/api/password",
        &json!({"current_password":"initial-owner-password","new_password":"rotated-owner-password"}),
        &first,
    );
    assert_eq!(changed.status, StatusCode::OK);
    let replacement = changed.cookie.unwrap();
    for stale in [&first, &second] {
        assert_eq!(
            get(&console, "/api/session", stale).status,
            StatusCode::UNAUTHORIZED
        );
    }
    assert_eq!(
        get(&console, "/api/session", &replacement).status,
        StatusCode::OK
    );
    assert_eq!(
        post(
            &console,
            "/api/login",
            &json!({"password":"initial-owner-password"}),
            "",
        )
        .status,
        StatusCode::UNAUTHORIZED
    );
    assert_eq!(
        post(
            &console,
            "/api/login",
            &json!({"password":"rotated-owner-password"}),
            "",
        )
        .status,
        StatusCode::OK
    );
}

#[test]
fn admin_session_cookie_and_lifetime_match_shared_console_policy() {
    let dir = tempfile::tempdir().unwrap();
    let db = dir.path().join("node.sqlite");
    let identity = Identity::generate().unwrap();
    let console = open(&db, &identity, &Policy::default());
    let setup = json!({"token":identity.initialization_token(),"password":"development-password"});
    let signed_in = post(&console, "/api/initialize", &setup, "");
    let session = signed_in.cookie.clone().unwrap();
    let set_cookie = console
        .render(signed_in)
        .headers()
        .get(hyper::header::SET_COOKIE)
        .unwrap()
        .to_str()
        .unwrap()
        .to_owned();
    assert!(
        set_cookie.contains(&format!(
            "Path=/api; HttpOnly; Secure; SameSite=Strict; Max-Age={}",
            ADMIN_SESSION_LIFETIME_MS / 1_000
        )),
        "{set_cookie}"
    );
    assert_eq!(
        console
            .dispatch(
                &Method::GET,
                "/api/session",
                &json!({}),
                client(&session),
                100 + ADMIN_SESSION_LIFETIME_MS - 1,
                None,
            )
            .unwrap()
            .status,
        StatusCode::OK
    );
    let logged_out = console
        .dispatch(
            &Method::POST,
            "/api/logout",
            &json!({}),
            client(&session),
            100 + ADMIN_SESSION_LIFETIME_MS - 1,
            None,
        )
        .unwrap();
    assert_eq!(logged_out.status, StatusCode::OK);
    let cleared_cookie = console
        .render(logged_out)
        .headers()
        .get(hyper::header::SET_COOKIE)
        .unwrap()
        .to_str()
        .unwrap()
        .to_owned();
    assert!(cleared_cookie.contains("Max-Age=0"), "{cleared_cookie}");
    let re_signed_in = post(
        &console,
        "/api/login",
        &json!({"password":"development-password"}),
        "",
    );
    let next_session = re_signed_in.cookie.unwrap();
    assert_eq!(
        console
            .dispatch(
                &Method::GET,
                "/api/session",
                &json!({}),
                client(&next_session),
                100 + ADMIN_SESSION_LIFETIME_MS,
                None,
            )
            .unwrap()
            .status,
        StatusCode::UNAUTHORIZED
    );
}

#[test]
fn native_console_aligns_error_codes_and_enrollment_payload_contract() {
    let dir = tempfile::tempdir().unwrap();
    let db = dir.path().join("node.sqlite");
    let identity = Identity::generate().unwrap();
    let console = open(&db, &identity, &Policy::default());
    let setup = json!({"token":identity.initialization_token(),"password":"development-password"});
    let session = post(&console, "/api/initialize", &setup, "")
        .cookie
        .unwrap();

    let invalid = post(
        &console,
        "/api/credentials",
        &json!({"name":"   "}),
        &session,
    );
    assert_eq!(invalid.status, StatusCode::BAD_REQUEST);
    assert_eq!(invalid.body["error"], "invalid_name");

    let secret = [17_u8; 32];
    let enrolled = post(
        &console,
        "/api/enrollments",
        &json!({
            "device_name":"Workstation",
            "claim_digest":text_id(&Digest::of(&secret).0),
        }),
        "",
    );
    assert_eq!(enrolled.status, StatusCode::OK);
    let pending = get(&console, "/api/enrollments", &session);
    assert_eq!(pending.body["enrollments"][0]["created_at"], 100);

    assert_eq!(
        post(
            &console,
            "/api/enrollments/approve",
            &enrolled.body,
            &session
        )
        .status,
        StatusCode::OK
    );
    let after_approve = get(&console, "/api/enrollments", &session);
    assert_eq!(after_approve.body, json!({"enrollments": []}));
    let claim_body = json!({
        "enrollment_id": enrolled.body["enrollment_id"],
        "claim_secret": text_id(&secret),
    });
    let claimed = post(&console, "/api/enrollments/claim", &claim_body, "");
    assert_eq!(claimed.status, StatusCode::OK);
    assert_eq!(claimed.body["role"], "owner");
    assert_eq!(claimed.body["expires_at"], enrolled.body["expires_at"]);
    let key = claimed.body["access_key"].as_str().unwrap();

    let installed = post(&console, "/api/enrollments/installed", &claim_body, "");
    assert_eq!(installed.status, StatusCode::OK);
    assert!(installed.body.get("managed_turn").is_none());
    assert!(admitted(&console, key));

    let next_secret = [18_u8; 32];
    let next_enrolled = post(
        &console,
        "/api/enrollments",
        &json!({
            "device_name":"Laptop",
            "claim_digest":text_id(&Digest::of(&next_secret).0),
        }),
        "",
    );
    assert_eq!(next_enrolled.status, StatusCode::OK);
    let visible = get(&console, "/api/enrollments", &session);
    assert_eq!(visible.body["enrollments"].as_array().unwrap().len(), 1);
    assert_eq!(
        visible.body["enrollments"][0]["enrollment_id"],
        next_enrolled.body["enrollment_id"]
    );

    assert_eq!(
        post(&console, "/api/enrollments/cancel", &claim_body, "").status,
        StatusCode::OK
    );
    assert!(!admitted(&console, key));
}

#[test]
fn uninitialized_console_reports_uninitialized_on_session_and_login_only() {
    let dir = tempfile::tempdir().unwrap();
    let db = dir.path().join("node.sqlite");
    let identity = Identity::generate().unwrap();
    let console = open(&db, &identity, &Policy::default());

    let session = get(&console, "/api/session", "");
    assert_eq!(session.status, StatusCode::UNAUTHORIZED);
    assert_eq!(session.body, json!({"error": "uninitialized"}));

    let login = post(
        &console,
        "/api/login",
        &json!({"password": "development-password"}),
        "",
    );
    assert_eq!(login.status, StatusCode::UNAUTHORIZED);
    assert_eq!(login.body, json!({"error": "uninitialized"}));

    let creds = get(&console, "/api/credentials", "");
    assert_eq!(creds.status, StatusCode::UNAUTHORIZED);
    assert_eq!(creds.body, json!({"error": "login_required"}));

    let setup =
        json!({"token": identity.initialization_token(), "password": "development-password"});
    assert_eq!(
        post(&console, "/api/initialize", &setup, "").status,
        StatusCode::OK
    );

    // Once initialized, unauthenticated session requests require login rather than initialization.
    let unauthed = get(&console, "/api/session", "");
    assert_eq!(unauthed.status, StatusCode::UNAUTHORIZED);
    assert_eq!(unauthed.body, json!({"error": "login_required"}));

    let signed_in = post(
        &console,
        "/api/login",
        &json!({"password": "development-password"}),
        "",
    );
    assert_eq!(signed_in.status, StatusCode::OK);
    assert!(signed_in.cookie.is_some());
}

#[test]
fn login_source_limits_survive_restart_without_blocking_another_network() {
    let dir = tempfile::tempdir().unwrap();
    let path = dir.path().join("node.sqlite");
    let identity = Identity::generate().unwrap();
    let console = open(&path, &identity, &Policy::default());
    let password = "development-password";
    let setup = json!({"token": identity.initialization_token(), "password": password});
    assert_eq!(
        post(&console, "/api/initialize", &setup, "").status,
        StatusCode::OK
    );
    // Malformed payloads fail fast without spending the login budget.
    for _ in 0..5 {
        let malformed = post(&console, "/api/login", &json!({}), "");
        assert_eq!(malformed.status, StatusCode::BAD_REQUEST);
        assert_eq!(malformed.body["error"], "invalid_request");
    }
    let login = json!({"password": password});
    assert_eq!(
        post(&console, "/api/login", &login, "").status,
        StatusCode::OK
    );
    // Exercise committed failures without running a password hash for each attempt.
    let rejected = json!({"password": "x".repeat(512)});
    for _ in 1..12 {
        assert_eq!(
            post(&console, "/api/login", &rejected, "").status,
            StatusCode::UNAUTHORIZED
        );
    }
    drop(console);
    let console = open(&path, &identity, &Policy::default());
    let limited = post(&console, "/api/login", &login, "");
    assert_eq!(limited.status, StatusCode::TOO_MANY_REQUESTS);
    assert_eq!(limited.body["error"], "slow_down");
    let remote_source = ClientSource::Resolved("192.0.2.1".parse().unwrap());
    let remote = Client {
        session: "",
        source: &remote_source,
    };
    let reply = console
        .dispatch(&Method::POST, "/api/login", &login, remote, 200, None)
        .unwrap();
    assert_eq!(reply.status, StatusCode::OK);
    assert!(reply.cookie.is_some());
}

#[test]
fn invalid_proxy_header_rejects_login_without_breaking_sessions_or_password_change() {
    let dir = tempfile::tempdir().unwrap();
    let path = dir.path().join("node.sqlite");
    let identity = Identity::generate().unwrap();
    let console = open(&path, &identity, &Policy::default());
    let setup =
        json!({"token": identity.initialization_token(), "password": "initial-owner-password"});
    let bad_source = ClientSource::InvalidProxyHeader {
        peer: std::net::Ipv4Addr::LOCALHOST.into(),
        reason: "trusted proxy source IP missing".into(),
    };
    let bad = |session| Client {
        session,
        source: &bad_source,
    };
    let initialized = console
        .dispatch(&Method::POST, "/api/initialize", &setup, bad(""), 100, None)
        .unwrap();
    assert_eq!(initialized.status, StatusCode::OK);
    let session = initialized.cookie.unwrap();

    let login = console
        .dispatch(
            &Method::POST,
            "/api/login",
            &json!({"password": "initial-owner-password"}),
            bad(""),
            100,
            None,
        )
        .unwrap();
    assert_eq!(login.status, StatusCode::BAD_REQUEST);
    assert_eq!(login.body, json!({"error": "invalid_proxy_source"}));

    assert_eq!(
        console
            .dispatch(
                &Method::GET,
                "/api/session",
                &json!({}),
                bad(&session),
                100,
                None
            )
            .unwrap()
            .status,
        StatusCode::OK
    );
    let rotated = console
        .dispatch(
            &Method::POST,
            "/api/password",
            &json!({"current_password": "initial-owner-password", "new_password": "rotated-owner-password"}),
            bad(&session),
            100,
            None,
        )
        .unwrap();
    assert_eq!(rotated.status, StatusCode::OK);
    let replacement = rotated.cookie.unwrap();
    assert_eq!(
        console
            .dispatch(
                &Method::POST,
                "/api/logout",
                &json!({}),
                bad(&replacement),
                100,
                None
            )
            .unwrap()
            .status,
        StatusCode::OK
    );
}

#[test]
fn concurrent_password_rotation_rejects_stale_unlocked_login() {
    let dir = tempfile::tempdir().unwrap();
    let path = dir.path().join("node.sqlite");
    let identity = Identity::generate().unwrap();
    let console = open(&path, &identity, &Policy::default());
    let setup =
        json!({"token": identity.initialization_token(), "password": "initial-owner-password"});
    let session = post(&console, "/api/initialize", &setup, "")
        .cookie
        .unwrap();
    let login_body = json!({"password": "initial-owner-password"});
    let caller = tokio_util::sync::CancellationToken::new();
    let stale_input = passwords::PasswordInput {
        body: &login_body,
        session: "",
        source: &LOCAL_SOURCE,
        caller: &caller,
    };
    let entry = console
        .admit_password(passwords::PasswordAction::Login)
        .unwrap();
    let passwords::AdmittedPassword { admitted, prepared } = console
        .begin_password(entry, &stale_input, || Ok(100))
        .unwrap();
    assert_eq!(
        post(
            &console,
            "/api/password",
            &json!({"current_password": "initial-owner-password", "new_password": "rotated-owner-password"}),
            &session,
        )
        .status,
        StatusCode::OK
    );
    let stale = console
        .complete_password_for_test(
            passwords::PasswordAction::Login,
            prepared,
            admitted.try_acquire_sync("login").unwrap(),
            "",
            || Ok(200),
            &caller,
        )
        .unwrap();
    assert_eq!(stale.status, StatusCode::UNAUTHORIZED);
    assert_eq!(stale.body, json!({"error": "invalid_password"}));
    assert!(stale.cookie.is_none());
}

fn open_contribution_fixture() -> (tempfile::TempDir, Console, crate::node::Runtime, String) {
    use crate::node::{Ceiling, Runtime, Settings};

    let dir = tempfile::tempdir().unwrap();
    let path = dir.path().join("node.sqlite");
    let endpoint = Endpoint::parse("wss://node.example/v2/ws").unwrap();
    let store = Database::open(&path, endpoint.identity).unwrap();
    let identity = Identity::generate().unwrap();
    let node = Runtime::default();
    node.identify(identity.clone()).unwrap();
    node.configure(
        Settings {
            ceiling: Ceiling {
                daily_bytes: Some(20_000_000),
                bytes_per_second: Some(4_000_000),
                connections: Some(12),
            },
            ..Settings::default()
        },
        store.clone(),
    )
    .unwrap();
    let console = Console::open(&endpoint, &store, node.access.clone(), &identity, None)
        .unwrap()
        .unwrap();
    let setup =
        json!({"token": identity.initialization_token(), "password": "development-password"});
    (dir, console, node, setup.to_string())
}

#[test]
fn contribution_endpoints_enforce_auth_and_capability_availability() {
    let (_dir, console, node, setup_raw) = open_contribution_fixture();
    let sample_policy = json!({
        "enabled": false,
        "daily_bytes": 1_000_000,
        "bytes_per_second": 2_000_000,
        "connections": 8,
        "host_uplink": null,
    });

    // Unauthenticated contribution reads and writes fail closed before touching runtime policy.
    for (method, body) in [(Method::GET, json!({})), (Method::POST, sample_policy)] {
        let reply = console
            .dispatch(
                &method,
                "/api/contribution",
                &body,
                client(""),
                10_000,
                Some(&node),
            )
            .unwrap();
        assert_eq!(reply.status, StatusCode::UNAUTHORIZED);
        assert_eq!(reply.body, json!({"error": "login_required"}));
    }

    let setup: Value = serde_json::from_str(&setup_raw).unwrap();
    let session = post(&console, "/api/initialize", &setup, "")
        .cookie
        .unwrap();

    let capabilities = |runtime: &crate::node::Runtime| {
        let reply = console
            .dispatch(
                &Method::GET,
                "/api/session",
                &json!({}),
                client(&session),
                10_000,
                Some(runtime),
            )
            .unwrap();
        assert_eq!(reply.status, StatusCode::OK);
        reply.body["capabilities"].clone()
    };
    assert_eq!(capabilities(&node)["owner_relay_priority"], true);

    // A STUN-only node can still expose contribution settings and a static ceiling.
    let mut settings = crate::node::Settings::default();
    settings.services.relay = false;
    settings.ceiling.bytes_per_second = Some(4_000_000);
    node.update(settings, crate::node::now()).unwrap();
    let disabled = capabilities(&node);
    assert_eq!(disabled["contribution"], true);
    assert_eq!(disabled["owner_relay_priority"], false);

    // Without local contribution support, capability is false and endpoints return 404.
    let no_local_node = crate::node::Runtime::default();
    assert_eq!(capabilities(&no_local_node)["contribution"], false);
    for method in [Method::GET, Method::POST] {
        let missing = console
            .dispatch(
                &method,
                "/api/contribution",
                &json!({}),
                client(&session),
                10_000,
                Some(&no_local_node),
            )
            .unwrap();
        assert_eq!(missing.status, StatusCode::NOT_FOUND);
    }
}

#[test]
fn contribution_endpoints_validate_and_persist_policy_updates() {
    let (_dir, console, node, setup_raw) = open_contribution_fixture();
    let setup: Value = serde_json::from_str(&setup_raw).unwrap();
    let session = post(&console, "/api/initialize", &setup, "")
        .cookie
        .unwrap();

    let call = |method: Method, body: &Value, now: u64| {
        console
            .dispatch(
                &method,
                "/api/contribution",
                body,
                client(&session),
                now,
                Some(&node),
            )
            .unwrap()
    };

    // GET returns current policy together with automatic defaults and configured static ceilings.
    let initial = call(Method::GET, &json!({}), 10_000);
    assert_eq!(initial.status, StatusCode::OK);
    assert_eq!(
        initial.body["policy"],
        json!({
            "enabled": true,
            "daily_bytes": null,
            "bytes_per_second": null,
            "connections": null,
            "host_uplink": null,
        })
    );
    assert_eq!(
        initial.body["defaults"],
        json!({"daily_bytes": 20_u64 * 1024 * 1024 * 1024, "connections": 64})
    );
    assert_eq!(
        initial.body["ceiling"],
        json!({"daily_bytes": 20_000_000, "bytes_per_second": 4_000_000, "connections": 12})
    );

    // Malformed or out-of-range policies are rejected with 400 invalid_request.
    for invalid in [
        json!({"bytes_per_second": 0}),
        json!({"connections": 0}),
        json!({"host_uplink": 0}),
        json!({"daily_bytes": u64::MAX}),
        json!({"enabled": null}),
        json!({"connections": 1}),
        json!({"enabled": true, "extra": 1}),
    ] {
        let rejected = call(Method::POST, &invalid, 10_000);
        assert_eq!(rejected.status, StatusCode::BAD_REQUEST, "{invalid}");
        assert_eq!(rejected.body, json!({"error": "invalid_request"}));
    }

    // Valid enabled update persists and returns the authoritative merged policy.
    let explicit = json!({
        "enabled": true,
        "daily_bytes": 5_000_000,
        "bytes_per_second": 1_500_000,
        "connections": 6,
        "host_uplink": 10_000_000,
    });
    let updated = call(Method::POST, &explicit, 20_000);
    assert_eq!(updated.status, StatusCode::OK);
    assert_eq!(updated.body["policy"], explicit);
    assert_eq!(call(Method::GET, &json!({}), 20_000).body, updated.body);

    // Partial limit updates merge only specified fields and clear explicit nulls.
    let patched = call(
        Method::POST,
        &json!({
            "daily_bytes": null,
            "connections": 10,
        }),
        25_000,
    );
    let expected_after_patch = json!({
        "enabled": true,
        "daily_bytes": null,
        "bytes_per_second": 1_500_000,
        "connections": 10,
        "host_uplink": 10_000_000,
    });
    assert_eq!(patched.status, StatusCode::OK);
    assert_eq!(patched.body["policy"], expected_after_patch);
    assert_eq!(
        call(Method::GET, &json!({}), 25_000).body["policy"],
        expected_after_patch
    );

    // Toggle-only updates preserve stored limits even when limits exceed JS safe integers.
    let extreme_limits = json!({
        "daily_bytes": i64::MAX as u64,
        "bytes_per_second": u64::MAX,
        "host_uplink": u64::MAX,
    });
    assert_eq!(
        call(Method::POST, &extreme_limits, 28_000).status,
        StatusCode::OK
    );
    let disabled = call(Method::POST, &json!({"enabled": false}), 30_000);
    let expected_disabled = json!({
        "enabled": false,
        "daily_bytes": i64::MAX as u64,
        "bytes_per_second": u64::MAX,
        "connections": 10,
        "host_uplink": u64::MAX,
    });
    assert_eq!(disabled.status, StatusCode::OK);
    assert_eq!(disabled.body["policy"], expected_disabled);
    let reenabled = call(Method::POST, &json!({"enabled": true}), 32_000);
    assert_eq!(reenabled.status, StatusCode::OK);
    assert_eq!(
        reenabled.body["policy"],
        json!({
                "enabled": true,
                "daily_bytes": i64::MAX as u64,
                "bytes_per_second": u64::MAX,
                "connections": 10,
                "host_uplink": u64::MAX,
        })
    );
    let cleared = call(Method::POST, &json!({"connections": null}), 33_000);
    assert_eq!(cleared.status, StatusCode::OK);
    assert_eq!(cleared.body["policy"]["connections"], Value::Null);
    assert_eq!(node.access.public_connections(), 12);
}

#[test]
fn enrollment_cancel_emits_info_trace_only_when_found() {
    let dir = tempfile::tempdir().unwrap();
    let db = dir.path().join("node.sqlite");
    let identity = Identity::generate().unwrap();
    let console = open(&db, &identity, &Policy::default());

    let secret = [29_u8; 32];
    let enrolled = post(
        &console,
        "/api/enrollments",
        &json!({
            "device_name": "Workstation",
            "claim_digest": text_id(&Digest::of(&secret).0),
        }),
        "",
    );
    assert_eq!(enrolled.status, StatusCode::OK);
    let enrollment_id = enrolled.body["enrollment_id"].as_str().unwrap().to_owned();

    let found_events = crate::test_support::capture_events(|| {
        let reply = post(
            &console,
            "/api/enrollments/cancel",
            &json!({
                "enrollment_id": enrollment_id,
                "claim_secret": text_id(&secret),
            }),
            "",
        );
        assert_eq!(reply.status, StatusCode::OK);
    });
    assert!(found_events.iter().any(|entry| {
        entry["fields"]["event"] == "enrollment_cancelled"
            && entry["fields"]["enrollment_id"] == enrollment_id
    }));

    let missing_events = crate::test_support::capture_events(|| {
        let reply = post(
            &console,
            "/api/enrollments/cancel",
            &json!({
                "enrollment_id": text_id(&[0xab_u8; 16]),
                "claim_secret": text_id(&secret),
            }),
            "",
        );
        assert_eq!(reply.status, StatusCode::OK);
    });
    assert!(
        !missing_events
            .iter()
            .any(|entry| entry["fields"]["event"] == "enrollment_cancelled")
    );
}
