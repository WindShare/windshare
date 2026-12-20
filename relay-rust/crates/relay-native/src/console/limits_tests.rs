use super::*;
use crate::{
    Database, Endpoint,
    console::{Console, database},
    node::{Identity, access::Service},
};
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
async fn password_budget_caps_active_and_queued_work_and_releases_on_cancel() {
    let budget = PasswordBudget::with_limits(2, 4);
    let a1 = budget.try_admit("login").unwrap();
    let a2 = budget.try_admit("login").unwrap();
    let a3 = budget.try_admit("login").unwrap();
    let a4 = budget.try_admit("login").unwrap();
    assert_eq!(
        budget.try_admit("login").err(),
        Some(ConsoleError::too_many_requests(
            "slow_down",
            PASSWORD_BUSY_RETRY_MS
        ))
    );

    let slot1 = a1.acquire().await;
    let slot2 = a2.acquire().await;
    assert_eq!(budget.available_permits(), (0, 0));

    let mut waiting3 = Box::pin(a3.acquire());
    let mut waiting4 = Box::pin(a4.acquire());
    assert!(
        futures_util::poll!(&mut waiting3).is_pending(),
        "third compute request must wait for one of the two compute permits"
    );
    assert!(futures_util::poll!(&mut waiting4).is_pending());

    // Dropping a cancelled waiter frees its in-flight admission slot immediately.
    drop(waiting4);
    assert_eq!(budget.available_permits(), (0, 1));
    let replacement = budget.try_admit("login").unwrap();
    assert_eq!(budget.available_permits(), (0, 0));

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
    assert_eq!(budget.available_permits(), (0, 0));

    drop(in_flight1);
    drop(slot2);
    drop(slot3);
    drop(replacement);
    assert_eq!(budget.available_permits(), (2, 4));
}

#[tokio::test]
async fn saturated_password_budget_rejects_excess_logins_without_stalling_fast_routes() {
    let dir = tempfile::tempdir().unwrap();
    let endpoint = Endpoint::parse("wss://node.example/v2/ws").unwrap();
    let store = Database::open(&dir.path().join("node.sqlite"), endpoint.identity).unwrap();
    let identity = Identity::generate().unwrap();
    let console = Console::open(&endpoint, &store, Service::default(), &identity, None)
        .unwrap()
        .unwrap();
    let source = ClientSource::Resolved(Ipv4Addr::LOCALHOST.into());
    let init = console
        .execute(
            Method::POST,
            "/api/initialize".into(),
            json!({"token": identity.initialization_token(), "password": "owner-password-123"}),
            String::new(),
            source.clone(),
            100,
            None,
        )
        .await
        .unwrap();
    assert_eq!(init.status, StatusCode::OK);
    let session = init.cookie.unwrap();

    // Hold both Argon2 compute permits to simulate saturated password verification.
    let slot1 = console
        .0
        .password_budget
        .try_admit("login")
        .unwrap()
        .acquire()
        .await;
    let slot2 = console
        .0
        .password_budget
        .try_admit("login")
        .unwrap()
        .acquire()
        .await;

    // Fast DB-only routes and oversized passwords bypass the Argon2 compute slots.
    let session_reply = console
        .execute(
            Method::GET,
            "/api/session".into(),
            json!({}),
            session.clone(),
            source.clone(),
            200,
            None,
        )
        .await
        .unwrap();
    assert_eq!(session_reply.status, StatusCode::OK);
    let oversized = console
        .execute(
            Method::POST,
            "/api/login".into(),
            json!({"password": "x".repeat(512)}),
            String::new(),
            source.clone(),
            200,
            None,
        )
        .await
        .unwrap();
    assert_eq!(oversized.status, StatusCode::UNAUTHORIZED);
    assert_eq!(oversized.body, json!({"error": "invalid_password"}));

    // Fill the remaining in-flight queue slots; the next login fails fast with slow_down.
    let mut queued = Vec::new();
    for _ in 2..MAX_IN_FLIGHT_PASSWORD_HASHES {
        queued.push(console.0.password_budget.try_admit("login").unwrap());
    }
    let busy = console
        .execute(
            Method::POST,
            "/api/login".into(),
            json!({"password": "owner-password-123"}),
            String::new(),
            source.clone(),
            200,
            None,
        )
        .await
        .unwrap();
    assert_eq!(busy.status, StatusCode::TOO_MANY_REQUESTS);
    assert_eq!(
        busy.body,
        json!({"error": "slow_down", "retry_after_ms": PASSWORD_BUSY_RETRY_MS})
    );

    // Free one queue slot and confirm a queued login waits asynchronously until a compute slot opens.
    queued.pop();
    let login_console = console.clone();
    let mut pending_login = Box::pin(login_console.execute(
        Method::POST,
        "/api/login".into(),
        json!({"password": "owner-password-123"}),
        String::new(),
        source.clone(),
        300,
        None,
    ));
    while console.0.password_budget.available_permits().1 > 0 {
        tokio::select! {
            _ = &mut pending_login => panic!("login must wait while both Argon2 slots are busy"),
            () = tokio::task::yield_now() => {}
        }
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
        console.0.password_budget.available_permits(),
        (
            MAX_CONCURRENT_PASSWORD_HASHES,
            MAX_IN_FLIGHT_PASSWORD_HASHES
        )
    );
}
