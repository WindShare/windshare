use super::*;
use crate::{
    console::tests::open,
    node::{Identity, access::Policy},
};
use hyper::{Method, StatusCode};
use serde_json::json;
use windshare_relay_console::ADMIN_SESSION_LIFETIME_MS;

const START: u64 = 100;
const INITIAL: &str = "initial-record";

fn initialized_console() -> (tempfile::TempDir, Console, String) {
    let dir = tempfile::tempdir().unwrap();
    let console = open(
        &dir.path().join("node.sqlite"),
        &Identity::generate().unwrap(),
        &Policy::default(),
    );
    // Exercise the transaction boundary without spending Argon2 time on each interleaving.
    let owner = console
        .finish_password(
            ComputedPassword::Initialize {
                new_hash: INITIAL.into(),
            },
            "",
            || Ok(START),
        )
        .unwrap()
        .cookie
        .unwrap();
    (dir, console, owner)
}

fn pending_change(console: &Console, owner: &str) -> ComputedPassword {
    let prepared = console
        .begin_password(PasswordAction::Change, &json!({}), owner, || Ok(START))
        .unwrap();
    let PreparedPassword::Change { stored_hash } = prepared else {
        panic!("missing password snapshot")
    };
    ComputedPassword::Change {
        previous_hash: stored_hash,
        new_hash: "replacement".into(),
    }
}

fn rejected(result: Result<Reply>) -> ConsoleError {
    result
        .err()
        .expect("stale authorization must fail")
        .downcast()
        .unwrap()
}

#[test]
fn management_continues_and_logout_supersedes_a_pending_password_change() {
    let (_dir, console, owner) = initialized_console();
    let change = pending_change(&console, &owner);
    assert!(console.0.db.try_lock().unwrap().is_autocommit());
    let devices = console
        .dispatch(
            &Method::GET,
            "/api/credentials",
            &json!({}),
            &owner,
            START,
            None,
        )
        .unwrap();
    assert_eq!(devices.status, StatusCode::OK);
    let logout = console
        .dispatch(
            &Method::POST,
            "/api/logout",
            &json!({}),
            &owner,
            START,
            None,
        )
        .unwrap();
    assert_eq!(logout.status, StatusCode::OK);
    assert_eq!(
        rejected(console.finish_password(change, &owner, || Ok(START))),
        ConsoleError::unauthorized("login_required")
    );
    let db = console.lock_db().unwrap();
    assert_eq!(stored_password(&db).unwrap().as_deref(), Some(INITIAL));
    assert!(!sessions::authenticated(&db, &owner, START).unwrap());
}

#[test]
fn password_change_rechecks_expiry_at_commit_without_another_cleanup() {
    let (_dir, console, owner) = initialized_console();
    let change = pending_change(&console, &owner);
    assert_eq!(
        rejected(console.finish_password(change, &owner, || Ok(START + ADMIN_SESSION_LIFETIME_MS))),
        ConsoleError::unauthorized("login_required")
    );
}

#[test]
fn stale_password_results_cannot_create_sessions_or_replace_a_newer_record() {
    let (_dir, console, owner) = initialized_console();
    let change = pending_change(&console, &owner);
    let login = console
        .begin_password(PasswordAction::Login, &json!({}), "", || Ok(START))
        .unwrap();
    let PreparedPassword::Login { stored_hash } = login else {
        panic!("missing password snapshot")
    };
    console
        .lock_db()
        .unwrap()
        .execute("UPDATE console_owner SET password='newer'", [])
        .unwrap();

    assert_eq!(
        rejected(console.finish_password(
            ComputedPassword::Login {
                expected_hash: stored_hash,
            },
            "",
            || Ok(START)
        )),
        ConsoleError::unauthorized("invalid_password")
    );
    assert_eq!(
        rejected(console.finish_password(change, &owner, || Ok(START))),
        ConsoleError::forbidden("invalid_password")
    );
    assert_eq!(
        rejected(console.finish_password(
            ComputedPassword::Initialize {
                new_hash: "late".into()
            },
            "",
            || Ok(START)
        )),
        ConsoleError::forbidden("initialization_consumed")
    );
    let db = console.lock_db().unwrap();
    assert_eq!(stored_password(&db).unwrap().as_deref(), Some("newer"));
    assert!(sessions::authenticated(&db, &owner, START).unwrap());
    assert_eq!(
        db.query_row("SELECT count(*) FROM console_sessions", [], |row| row
            .get::<_, u32>(0))
            .unwrap(),
        1
    );
}

#[test]
fn failed_password_checks_consume_independent_attempt_budgets() {
    let (_dir, console, owner) = initialized_console();
    let body = json!({"password":"wrong", "current_password":"wrong", "new_password":"replacement-password"});
    for path in ["/api/login", "/api/password"] {
        let attempt = || {
            console
                .dispatch(&Method::POST, path, &body, &owner, START, None)
                .unwrap()
        };
        for _ in 0..MAX_LOGIN_ATTEMPTS {
            assert_eq!(attempt().body["error"], "invalid_password");
        }
        assert_eq!(attempt().status, StatusCode::TOO_MANY_REQUESTS);
    }
}

#[test]
fn initialize_rejects_invalid_password_before_starting_hashing() {
    let dir = tempfile::tempdir().unwrap();
    let identity = Identity::generate().unwrap();
    let console = open(
        &dir.path().join("node.sqlite"),
        &identity,
        &Policy::default(),
    );
    let result = console.begin_password(
        PasswordAction::Initialize,
        &json!({"token": identity.initialization_token(), "password": "short"}),
        "",
        || Ok(START),
    );
    assert_eq!(
        result.err().unwrap().downcast::<ConsoleError>().unwrap(),
        ConsoleError::bad_request("invalid_request")
    );
    let db = console.lock_db().unwrap();
    assert_eq!(stored_password(&db).unwrap(), None);
}

#[test]
fn abandoned_caller_aborts_password_request_without_mutating_state() {
    let (_dir, console, owner) = initialized_console();
    let caller = CallerState::active();
    caller.abandon();
    let result = {
        let permit = console.0.password_gate.try_acquire().unwrap();
        console.password_request(
            &permit,
            PasswordAction::Change,
            &json!({"current_password": "ignored", "new_password": "replacement-password"}),
            &owner,
            || Ok(START),
            &caller,
        )
    };
    assert!(result.is_err());
    let db = console.lock_db().unwrap();
    assert_eq!(stored_password(&db).unwrap().as_deref(), Some(INITIAL));
    assert!(sessions::authenticated(&db, &owner, START).unwrap());
}
