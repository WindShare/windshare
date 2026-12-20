use super::*;
use crate::{
    Database, Endpoint,
    console::{Client, Console, database, passwords::PasswordAction},
    node::{Identity, access::Service},
};
use futures_util::FutureExt;
use hyper::{Method, StatusCode};
use rusqlite::Connection;
use serde_json::json;
use std::net::Ipv4Addr;

fn spend_source(
    db: &mut Connection,
    source: &ClientSource,
    operation: Operation,
    now: u64,
) -> Option<ConsoleError> {
    let tx = database::Management::begin(db, now).unwrap();
    let limiter = Limiter {
        source,
        key: &[7; 32],
    };
    let rejected = limiter
        .throttle(&tx.db, operation, tx.now())
        .err()
        .map(|e| e.downcast().unwrap());
    // A policy rejection is a normal committed response in the console.
    tx.commit().unwrap();
    rejected
}

fn spend(db: &mut Connection, ip: IpAddr, operation: Operation, now: u64) -> Option<ConsoleError> {
    spend_source(db, &ClientSource::Resolved(ip), operation, now)
}

fn open_console() -> (tempfile::TempDir, Identity, Console) {
    let dir = tempfile::tempdir().unwrap();
    let endpoint = Endpoint::parse("wss://node.example/v2/ws").unwrap();
    let store = Database::open(&dir.path().join("node.sqlite"), endpoint.identity).unwrap();
    let identity = Identity::generate().unwrap();
    let console = Console::open(&endpoint, &store, Service::default(), &identity, None)
        .unwrap()
        .unwrap();
    (dir, identity, console)
}

fn attempt_rows(console: &Console) -> u32 {
    console
        .lock_db()
        .unwrap()
        .query_row("SELECT count(*) FROM console_attempts", [], |r| r.get(0))
        .unwrap()
}

fn attempts_for_scope(console: &Console, scope: &str) -> u32 {
    console
        .lock_db()
        .unwrap()
        .query_row(
            "SELECT attempts FROM console_attempts WHERE scope=?1",
            [scope],
            |r| r.get(0),
        )
        .optional()
        .unwrap()
        .unwrap_or(0)
}

#[test]
fn node_and_source_share_a_window_and_only_admitted_requests_consume_both() {
    let mut db = Connection::open_in_memory().unwrap();
    database::initialize(&db).unwrap();
    let sources: [IpAddr; 4] = [
        Ipv4Addr::new(192, 0, 2, 1).into(),
        "2001:db8:1::1".parse().unwrap(),
        Ipv4Addr::new(192, 0, 2, 2).into(),
        "2001:db8:2::1".parse().unwrap(),
    ];
    let first_v4 = Ipv4Addr::new(192, 0, 2, 1);
    let start = 1_000;
    let end = start + WINDOW_MS;
    for _ in 0..12 {
        assert_eq!(spend(&mut db, sources[0], Operation::Login, start), None);
    }
    for _ in 0..5 {
        assert_eq!(
            spend(
                &mut db,
                first_v4.to_ipv6_mapped().into(),
                Operation::Login,
                end - 300
            ),
            Some(ConsoleError::too_many_requests("slow_down", 300))
        );
    }
    // Dual-stack or multiple distinct sources each get their own 12/min allowance up to 48/min.
    for &source in &sources[1..] {
        for _ in 0..12 {
            assert_eq!(spend(&mut db, source, Operation::Login, end - 200), None);
        }
    }
    let fifth: IpAddr = "192.0.2.9".parse().unwrap();
    assert_eq!(
        spend(&mut db, fifth, Operation::Login, end - 1),
        Some(ConsoleError::too_many_requests("slow_down", 1))
    );
    // Rejected newcomers must not allocate any more rows after node saturation.
    let rows: u32 = db
        .query_row("SELECT count(*) FROM console_attempts", [], |r| r.get(0))
        .unwrap();
    assert_eq!(rows, 5);
    assert_eq!(
        spend(&mut db, sources[0], Operation::Enrollment, end - 1),
        None
    );
    assert_eq!(
        spend(&mut db, sources[0], Operation::PasswordChange, end - 1),
        None
    );
    assert_eq!(spend(&mut db, sources[0], Operation::Login, end), None);
    let stale: u32 = db
        .query_row(
            "SELECT count(*) FROM console_attempts WHERE expires <= ?1",
            [i64::try_from(end).unwrap()],
            |r| r.get(0),
        )
        .unwrap();
    assert_eq!(stale, 0);
}

#[test]
fn prepare_without_commit_leaves_attempt_counters_untouched() {
    let mut db = Connection::open_in_memory().unwrap();
    database::initialize(&db).unwrap();
    let source = ClientSource::Resolved(Ipv4Addr::new(192, 0, 2, 42).into());
    let limiter = Limiter {
        source: &source,
        key: &[7; 32],
    };
    let tx = database::Management::begin(&mut db, 1_000).unwrap();
    let charge = limiter.prepare(&tx.db, Operation::Login, tx.now()).unwrap();
    drop(charge);
    tx.commit().unwrap();
    let rows: u32 = db
        .query_row("SELECT count(*) FROM console_attempts", [], |r| r.get(0))
        .unwrap();
    assert_eq!(rows, 0);
}

#[test]
fn enrollment_allows_a_shared_exit_burst_and_preserves_room_for_other_networks() {
    let mut db = Connection::open_in_memory().unwrap();
    database::initialize(&db).unwrap();
    let office: IpAddr = "2001:db8:1::1".parse().unwrap();
    let colleague: IpAddr = "2001:db8:1::2".parse().unwrap();
    let other_networks: [IpAddr; 3] = [
        "2001:db8:1:1::1".parse().unwrap(),
        "2001:db8:1:2::1".parse().unwrap(),
        "2001:db8:1:3::1".parse().unwrap(),
    ];
    for _ in 0..30 {
        assert_eq!(spend(&mut db, office, Operation::Enrollment, 1), None);
    }
    assert_eq!(
        spend(&mut db, colleague, Operation::Enrollment, 2),
        Some(ConsoleError::too_many_requests("slow_down", WINDOW_MS - 1))
    );
    for network in other_networks {
        for _ in 0..30 {
            assert_eq!(spend(&mut db, network, Operation::Enrollment, 3), None);
        }
    }
    let fifth: IpAddr = "2001:db8:1:4::1".parse().unwrap();
    assert_eq!(
        spend(&mut db, fifth, Operation::Enrollment, 4),
        Some(ConsoleError::too_many_requests("slow_down", WINDOW_MS - 3))
    );
}

#[test]
fn invalid_proxy_header_refuses_source_limited_operations_without_affecting_password_change() {
    let mut db = Connection::open_in_memory().unwrap();
    database::initialize(&db).unwrap();
    let bad = ClientSource::InvalidProxyHeader {
        peer: Ipv4Addr::LOCALHOST.into(),
        reason: "trusted proxy source IP missing".into(),
    };
    for operation in [Operation::Login, Operation::Enrollment] {
        assert_eq!(
            spend_source(&mut db, &bad, operation, 100),
            Some(ConsoleError::bad_request("invalid_proxy_source"))
        );
    }
    let rows: u32 = db
        .query_row("SELECT count(*) FROM console_attempts", [], |r| r.get(0))
        .unwrap();
    assert_eq!(rows, 0);
    assert_eq!(
        spend_source(&mut db, &bad, Operation::PasswordChange, 100),
        None
    );
}

#[test]
fn counter_ignores_expired_rows_and_resets_without_prior_cleanup() {
    let mut db = Connection::open_in_memory().unwrap();
    database::initialize(&db).unwrap();
    let source = ClientSource::Resolved(Ipv4Addr::new(192, 0, 2, 10).into());
    let limiter = Limiter {
        source: &source,
        key: &[7; 32],
    };
    for _ in 0..12 {
        assert_eq!(
            spend_source(&mut db, &source, Operation::Login, 1_000),
            None
        );
    }
    // Bypass Management::begin cleanup to prove counter/increment never emit retry_after_ms == 0.
    let tx = db.transaction().unwrap();
    limiter
        .throttle(&tx, Operation::Login, 1_000 + WINDOW_MS)
        .unwrap();
    let (attempts, expires): (u32, i64) = tx
        .query_row(
            "SELECT attempts, expires FROM console_attempts WHERE scope='login'",
            [],
            |r| Ok((r.get(0)?, r.get(1)?)),
        )
        .unwrap();
    assert_eq!(attempts, 1);
    assert_eq!(expires, i64::try_from(1_000 + 2 * WINDOW_MS).unwrap());
    tx.commit().unwrap();
}

#[tokio::test]
#[expect(
    clippy::significant_drop_tightening,
    reason = "test deliberately holds permits across assertions to verify saturation and handoff"
)]
async fn password_budget_caps_active_and_queued_work_and_isolates_lanes() {
    let budget = PasswordBudget::with_lane_limits(2, 4, 1, 2);
    let a1 = budget.try_admit(PasswordLane::Public, "login").unwrap();
    let a2 = budget.try_admit(PasswordLane::Public, "login").unwrap();
    let a3 = budget.try_admit(PasswordLane::Public, "login").unwrap();
    let a4 = budget.try_admit(PasswordLane::Public, "login").unwrap();
    assert_eq!(
        budget.try_admit(PasswordLane::Public, "login").err(),
        Some(ConsoleError::service_unavailable(
            "server_busy",
            PASSWORD_BUSY_RETRY_MS
        ))
    );
    // Saturating the public lane must leave the privileged lane completely untouched.
    assert_eq!(budget.available_permits(PasswordLane::Privileged), (1, 2));
    let p1 = budget
        .try_admit(PasswordLane::Privileged, "password_change")
        .unwrap();
    let p2 = budget
        .try_admit(PasswordLane::Privileged, "initialize")
        .unwrap();
    assert_eq!(
        budget
            .try_admit(PasswordLane::Privileged, "password_change")
            .err(),
        Some(ConsoleError::service_unavailable(
            "server_busy",
            PASSWORD_BUSY_RETRY_MS
        ))
    );
    drop(p1);
    drop(p2);
    assert_eq!(budget.available_permits(PasswordLane::Privileged), (1, 2));

    let slot1 = a1.acquire().await;
    let slot2 = a2.acquire().await;
    assert_eq!(budget.available_permits(PasswordLane::Public), (0, 0));

    let mut waiting3 = Box::pin(a3.acquire());
    let mut waiting4 = Box::pin(a4.acquire());
    assert!(
        futures_util::poll!(&mut waiting3).is_pending(),
        "third compute request must wait for one of the two compute permits"
    );
    assert!(futures_util::poll!(&mut waiting4).is_pending());

    // Dropping a cancelled waiter frees its in-flight admission slot immediately.
    drop(waiting4);
    assert_eq!(budget.available_permits(PasswordLane::Public), (0, 1));
    let replacement = budget.try_admit(PasswordLane::Public, "login").unwrap();
    assert_eq!(budget.available_permits(PasswordLane::Public), (0, 0));

    // Finishing Argon2 releases the compute permit while the DB commit still holds in_flight,
    // immediately handing the compute slot to the waiting third request.
    let (value, in_flight1) = slot1.run(|| 42);
    assert_eq!(value, 42);
    let slot3 = match futures_util::poll!(&mut waiting3) {
        std::task::Poll::Ready(slot) => slot,
        std::task::Poll::Pending => {
            panic!("releasing compute permit must wake waiting request immediately")
        }
    };
    assert_eq!(budget.available_permits(PasswordLane::Public), (0, 0));

    drop(in_flight1);
    drop(slot2);
    drop(slot3);
    drop(replacement);
    assert_eq!(budget.available_permits(PasswordLane::Public), (2, 4));
}

fn saturate_public(console: &Console) -> Vec<AdmittedPasswordWork> {
    (0..MAX_IN_FLIGHT_PUBLIC_PASSWORD_HASHES)
        .map(|_| {
            console
                .0
                .password_budget
                .try_admit(PasswordLane::Public, "login")
                .unwrap()
        })
        .collect()
}

#[tokio::test]
async fn saturated_public_lane_returns_server_busy_without_spending_login_quota() {
    let (_dir, identity, console) = open_console();
    let source = ClientSource::Resolved(Ipv4Addr::LOCALHOST.into());
    let init = console
        .run_password_with_clock(
            PasswordAction::Initialize,
            json!({"token": identity.initialization_token(), "password": "owner-password-123"}),
            String::new(),
            source.clone(),
            || Ok(100),
        )
        .await
        .unwrap();
    assert_eq!(init.status, StatusCode::OK);

    let full_load = saturate_public(&console);
    // Repeated load-shed logins return 503 server_busy and never burn source or node quota.
    for _ in 0..15 {
        let busy = console
            .run_password_with_clock(
                PasswordAction::Login,
                json!({"password": "owner-password-123"}),
                String::new(),
                source.clone(),
                || Ok(200),
            )
            .await
            .unwrap();
        assert_eq!(busy.status, StatusCode::SERVICE_UNAVAILABLE);
        assert_eq!(
            busy.body,
            json!({"error": "server_busy", "retry_after_ms": PASSWORD_BUSY_RETRY_MS})
        );
    }
    assert_eq!(attempt_rows(&console), 0);
    drop(full_load);

    // After load clears, the caller still owns the full 12/min login allowance.
    let signed_in = console
        .run_password_with_clock(
            PasswordAction::Login,
            json!({"password": "owner-password-123"}),
            String::new(),
            source.clone(),
            || Ok(300),
        )
        .await
        .unwrap();
    assert_eq!(signed_in.status, StatusCode::OK);
    assert!(signed_in.cookie.is_some());

    // Use oversized passwords to verify the exact remaining 11 attempts without running 11 Argon2 hashes.
    for _ in 1..12 {
        let rejected = console
            .run_password_with_clock(
                PasswordAction::Login,
                json!({"password": "x".repeat(512)}),
                String::new(),
                source.clone(),
                || Ok(400),
            )
            .await
            .unwrap();
        assert_eq!(rejected.status, StatusCode::UNAUTHORIZED);
        assert_eq!(rejected.body, json!({"error": "invalid_password"}));
    }
    assert_eq!(attempts_for_scope(&console, "login"), 12);

    // When the public lane is saturated again, overload sheds lock-free before DB rate checks;
    // once capacity frees, the caller still receives 429 slow_down with exact remaining window.
    let full_again = saturate_public(&console);
    let busy_again = console
        .run_password_with_clock(
            PasswordAction::Login,
            json!({"password": "owner-password-123"}),
            String::new(),
            source.clone(),
            || Ok(500),
        )
        .await
        .unwrap();
    assert_eq!(busy_again.status, StatusCode::SERVICE_UNAVAILABLE);
    assert_eq!(
        busy_again.body,
        json!({"error": "server_busy", "retry_after_ms": PASSWORD_BUSY_RETRY_MS})
    );
    drop(full_again);

    let limited = console
        .run_password_with_clock(
            PasswordAction::Login,
            json!({"password": "owner-password-123"}),
            String::new(),
            source,
            || Ok(500),
        )
        .await
        .unwrap();
    assert_eq!(limited.status, StatusCode::TOO_MANY_REQUESTS);
    assert_eq!(limited.body["error"], "slow_down");
    assert_eq!(limited.body["retry_after_ms"], 300 + WINDOW_MS - 500);
}

#[tokio::test]
async fn saturated_public_login_sheds_without_waiting_for_db_lock() {
    let (_dir, _identity, console) = open_console();
    let source = ClientSource::Resolved(Ipv4Addr::LOCALHOST.into());
    let full_load = saturate_public(&console);
    {
        let _db = console.lock_db().unwrap();
        let reply = console
            .run_password_with_clock(
                PasswordAction::Login,
                json!({"password": "owner-password-123"}),
                String::new(),
                source,
                || Ok(200),
            )
            .now_or_never()
            .expect("saturated login must shed before spawn_blocking or SQLite mutex")
            .unwrap();
        assert_eq!(reply.status, StatusCode::SERVICE_UNAVAILABLE);
        assert_eq!(
            reply.body,
            json!({"error": "server_busy", "retry_after_ms": PASSWORD_BUSY_RETRY_MS})
        );
    }
    assert_eq!(attempt_rows(&console), 0);
    drop(full_load);
}

#[tokio::test]
async fn queued_public_login_waits_asynchronously_without_stalling_fast_routes() {
    let (_dir, identity, console) = open_console();
    let source = ClientSource::Resolved(Ipv4Addr::LOCALHOST.into());
    let init = console
        .run_password_with_clock(
            PasswordAction::Initialize,
            json!({"token": identity.initialization_token(), "password": "owner-password-123"}),
            String::new(),
            source.clone(),
            || Ok(100),
        )
        .await
        .unwrap();
    assert_eq!(init.status, StatusCode::OK);
    let session = init.cookie.unwrap();

    // Hold both public compute slots and leave one queue slot open.
    let slot1 = console
        .0
        .password_budget
        .try_admit(PasswordLane::Public, "login")
        .unwrap()
        .acquire()
        .await;
    let slot2 = console
        .0
        .password_budget
        .try_admit(PasswordLane::Public, "login")
        .unwrap()
        .acquire()
        .await;
    let mut queued = Vec::new();
    for _ in 3..MAX_IN_FLIGHT_PUBLIC_PASSWORD_HASHES {
        queued.push(
            console
                .0
                .password_budget
                .try_admit(PasswordLane::Public, "login")
                .unwrap(),
        );
    }

    // Fast DB-only routes remain unaffected while Argon2 compute slots are busy.
    let session_reply = console
        .dispatch(
            &Method::GET,
            "/api/session",
            &json!({}),
            Client {
                session: &session,
                source: &source,
            },
            200,
            None,
        )
        .unwrap();
    assert_eq!(session_reply.status, StatusCode::OK);

    // An admitted login waits asynchronously until one compute permit opens.
    let login_console = console.clone();
    let mut pending_login = Box::pin(login_console.run_password_with_clock(
        PasswordAction::Login,
        json!({"password": "owner-password-123"}),
        String::new(),
        source,
        || Ok(300),
    ));
    while console
        .0
        .password_budget
        .available_permits(PasswordLane::Public)
        .1
        > 0
        || attempts_for_scope(&console, "login") == 0
    {
        tokio::select! {
            _ = &mut pending_login => panic!("login must wait while both Argon2 slots are busy"),
            () = tokio::time::sleep(std::time::Duration::from_millis(5)) => {}
        }
    }
    tokio::select! {
        _ = &mut pending_login => panic!("admitted login must stay parked until a compute slot frees"),
        () = tokio::time::sleep(std::time::Duration::from_millis(10)) => {}
    }
    assert!(
        futures_util::poll!(&mut pending_login).is_pending(),
        "admitted login must stay parked until a compute slot frees"
    );
    drop(slot1);
    let completed = pending_login.await.unwrap();
    assert_eq!(completed.status, StatusCode::OK);
    assert!(completed.cookie.is_some());

    drop(queued);
    drop(slot2);
    assert_eq!(
        console
            .0
            .password_budget
            .available_permits(PasswordLane::Public),
        (
            MAX_CONCURRENT_PUBLIC_PASSWORD_HASHES,
            MAX_IN_FLIGHT_PUBLIC_PASSWORD_HASHES
        )
    );
}

#[tokio::test]
async fn saturated_public_lane_never_blocks_privileged_initialize_or_password_change() {
    let (_dir, identity, console) = open_console();
    let source = ClientSource::Resolved(Ipv4Addr::LOCALHOST.into());

    // Completely saturate the public login lane before initialization.
    let public_load = saturate_public(&console);

    // Bootstrap initialization succeeds immediately on the privileged lane.
    let init = console
        .run_password_with_clock(
            PasswordAction::Initialize,
            json!({"token": identity.initialization_token(), "password": "owner-password-123"}),
            String::new(),
            source.clone(),
            || Ok(100),
        )
        .await
        .unwrap();
    assert_eq!(init.status, StatusCode::OK);
    let session = init.cookie.unwrap();

    // Unauthenticated login is still shed with 503 server_busy while public lane is full.
    let busy_login = console
        .run_password_with_clock(
            PasswordAction::Login,
            json!({"password": "owner-password-123"}),
            String::new(),
            source.clone(),
            || Ok(150),
        )
        .await
        .unwrap();
    assert_eq!(busy_login.status, StatusCode::SERVICE_UNAVAILABLE);
    assert_eq!(busy_login.body["error"], "server_busy");

    // Authenticated admin password change still succeeds immediately on the privileged lane.
    let rotated = console
        .run_password_with_clock(
            PasswordAction::Change,
            json!({"current_password": "owner-password-123", "new_password": "rotated-password-456"}),
            session,
            source.clone(),
            || Ok(200),
        )
        .await
        .unwrap();
    assert_eq!(rotated.status, StatusCode::OK);
    let new_session = rotated.cookie.unwrap();
    assert_eq!(attempts_for_scope(&console, "password_change"), 1);

    // Saturating the privileged lane returns 503 server_busy without burning password_change quota.
    let mut privileged_load = Vec::new();
    for _ in 0..MAX_IN_FLIGHT_PRIVILEGED_PASSWORD_HASHES {
        privileged_load.push(
            console
                .0
                .password_budget
                .try_admit(PasswordLane::Privileged, "password_change")
                .unwrap(),
        );
    }
    let busy_change = console
        .run_password_with_clock(
            PasswordAction::Change,
            json!({"current_password": "rotated-password-456", "new_password": "another-password-789"}),
            new_session,
            source,
            || Ok(250),
        )
        .await
        .unwrap();
    assert_eq!(busy_change.status, StatusCode::SERVICE_UNAVAILABLE);
    assert_eq!(
        busy_change.body,
        json!({"error": "server_busy", "retry_after_ms": PASSWORD_BUSY_RETRY_MS})
    );
    assert_eq!(attempts_for_scope(&console, "password_change"), 1);

    drop(privileged_load);
    drop(public_load);
}
