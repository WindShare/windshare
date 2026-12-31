use super::*;
use crate::{
    config::HTTP_REQUEST_TIMEOUT,
    console::{
        limits::PasswordLane,
        tests::{LOCAL_SOURCE, open},
    },
    node::{Identity, Runtime, access::Policy},
};
use futures_util::FutureExt;

#[tokio::test]
async fn dropped_request_leaves_non_password_routes_unblocked_and_releases_permits() {
    let dir = tempfile::tempdir().unwrap();
    let identity = Identity::generate().unwrap();
    let console = open(
        &dir.path().join("node.sqlite"),
        &identity,
        &Policy::default(),
    );
    let node = Runtime::default();
    let post = |path: &'static str| {
        console.run(
            Route::new(Method::POST, path.parse().unwrap()),
            json!({}),
            String::new(),
            LOCAL_SOURCE.clone(),
            &node,
        )
    };

    // Hold the database lock so the blocking prepare worker cannot finish
    // before we drop its HTTP future, regardless of thread scheduling.
    {
        let _db = console.lock_db().unwrap();
        assert!(post("/api/login?from=test").now_or_never().is_none());
    }
    let session = console.run(
        Route::new(Method::GET, "/api/session".parse().unwrap()),
        json!({}),
        String::new(),
        LOCAL_SOURCE.clone(),
        &node,
    );
    let reply = tokio::time::timeout(HTTP_REQUEST_TIMEOUT, session)
        .await
        .unwrap()
        .unwrap();
    assert_eq!(reply.body["error"], "uninitialized");
    // The dropped login worker holds its pre-admitted public permit until it wakes
    // from `lock_db()` and observes cancellation; wait briefly for that release.
    let deadline = tokio::time::Instant::now() + HTTP_REQUEST_TIMEOUT;
    while console
        .0
        .password_budget
        .available_permits(PasswordLane::Public)
        != (2, 6)
    {
        assert!(
            tokio::time::Instant::now() < deadline,
            "timed out waiting for dropped login worker to release public permit"
        );
        tokio::time::sleep(std::time::Duration::from_millis(5)).await;
    }
}

#[tokio::test]
async fn queued_password_request_cancels_without_spawning_compute_worker_when_dropped() {
    let dir = tempfile::tempdir().unwrap();
    let identity = Identity::generate().unwrap();
    let console = open(
        &dir.path().join("node.sqlite"),
        &identity,
        &Policy::default(),
    );
    console
        .lock_db()
        .unwrap()
        .execute("INSERT INTO console_owner VALUES(1,'initial-record')", [])
        .unwrap();
    let node = Runtime::default();

    // Hold both public compute permits so the next admitted login queues asynchronously.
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

    let mut queued = Box::pin(console.run(
        Route::new(Method::POST, "/api/login".parse().unwrap()),
        json!({"password": "wrong"}),
        String::new(),
        LOCAL_SOURCE.clone(),
        &node,
    ));
    // Wait until begin_password commits its admission and parks on the compute semaphore.
    let deadline = tokio::time::Instant::now() + HTTP_REQUEST_TIMEOUT;
    loop {
        let admitted = console
            .0
            .password_budget
            .available_permits(PasswordLane::Public)
            .1
            == 3
            && console
                .lock_db()
                .unwrap()
                .query_row("SELECT count(*) FROM console_attempts", [], |row| {
                    row.get::<_, u32>(0)
                })
                .unwrap()
                == 2;
        if admitted {
            // Advance queued past spawn_blocking completion into `admitted.acquire().await`.
            tokio::select! {
                _ = &mut queued => panic!("queued login must wait while both public compute slots are busy"),
                () = tokio::time::sleep(std::time::Duration::from_millis(10)) => {}
            }
            break;
        }
        assert!(
            tokio::time::Instant::now() < deadline,
            "timed out waiting for login admission"
        );
        tokio::select! {
            _ = &mut queued => panic!("queued login must wait while both public compute slots are busy"),
            () = tokio::time::sleep(std::time::Duration::from_millis(5)) => {}
        }
    }
    assert!(queued.as_mut().now_or_never().is_none());
    drop(queued);
    // Dropping the parked future releases its in-flight permit immediately without spawning Argon2.
    assert_eq!(
        console
            .0
            .password_budget
            .available_permits(PasswordLane::Public),
        (0, 4)
    );

    drop(slot1);
    drop(slot2);
    assert_eq!(
        console
            .0
            .password_budget
            .available_permits(PasswordLane::Public),
        (2, 6)
    );
}

#[tokio::test]
async fn abandoned_initialize_request_skips_commit_after_drop() {
    let dir = tempfile::tempdir().unwrap();
    let identity = Identity::generate().unwrap();
    let console = open(
        &dir.path().join("node.sqlite"),
        &identity,
        &Policy::default(),
    );
    let node = Runtime::default();
    let setup = json!({
        "token": identity.initialization_token(),
        "password": "development-password",
    });

    {
        let _db = console.lock_db().unwrap();
        let init = console.run(
            Route::new(Method::POST, "/api/initialize".parse().unwrap()),
            setup,
            String::new(),
            LOCAL_SOURCE.clone(),
            &node,
        );
        assert!(init.now_or_never().is_none());
    }
    let session = console
        .run(
            Route::new(Method::GET, "/api/session".parse().unwrap()),
            json!({}),
            String::new(),
            LOCAL_SOURCE.clone(),
            &node,
        )
        .await
        .unwrap();
    assert_eq!(session.body["error"], "uninitialized");
    assert_eq!(
        console
            .0
            .password_budget
            .available_permits(PasswordLane::Privileged),
        (1, 2)
    );
}

#[tokio::test]
async fn abandoned_login_waiting_for_database_does_not_consume_attempt() {
    let dir = tempfile::tempdir().unwrap();
    let identity = Identity::generate().unwrap();
    let console = open(
        &dir.path().join("node.sqlite"),
        &identity,
        &Policy::default(),
    );
    console
        .lock_db()
        .unwrap()
        .execute("INSERT INTO console_owner VALUES(1,'initial-record')", [])
        .unwrap();
    let node = Runtime::default();

    {
        let _db = console.lock_db().unwrap();
        let login = console.run(
            Route::new(Method::POST, "/api/login".parse().unwrap()),
            json!({"password": "wrong"}),
            String::new(),
            LOCAL_SOURCE.clone(),
            &node,
        );
        assert!(login.now_or_never().is_none());
    }
    let session = console
        .run(
            Route::new(Method::GET, "/api/session".parse().unwrap()),
            json!({}),
            String::new(),
            LOCAL_SOURCE.clone(),
            &node,
        )
        .await
        .unwrap();
    assert_eq!(session.body["error"], "login_required");
    let attempts: u32 = console
        .lock_db()
        .unwrap()
        .query_row("SELECT count(*) FROM console_attempts", [], |row| {
            row.get(0)
        })
        .unwrap();
    assert_eq!(attempts, 0);
}

async fn raw_console_http(console: Console, node: Runtime, request: &[u8]) -> String {
    use crate::{
        config::Endpoint,
        connection::{Capacity, ConnectionLimits},
        environment::{Environment, NativeEnvironment},
        http::{Ingress, OriginPolicy, SourcePolicy},
        test_support::connection,
    };
    use std::{net::SocketAddr, time::Duration};
    use tokio::io::{AsyncReadExt, AsyncWriteExt};
    use windshare_relay_core::share::AttemptRate;

    let _ = node.console.set(console);
    let environment = NativeEnvironment::new().unwrap();
    let capacity = Capacity::new(
        ConnectionLimits {
            senders: 1,
            receivers: 1,
            controls: 1,
            senders_per_source: 1,
            receivers_per_source: 1,
            controls_per_source: 1,
        },
        AttemptRate {
            burst: 8,
            refill: Duration::from_secs(3600),
        },
        environment.now(),
    )
    .unwrap();
    let ingress = Ingress::new(
        Endpoint::parse("wss://node.example/v2/ws").unwrap(),
        OriginPolicy::default(),
        SourcePolicy::default(),
        capacity,
        environment,
    )
    .with_node(node);
    let peer: SocketAddr = "127.0.0.1:12345".parse().unwrap();
    let (server, mut client) = tokio::io::duplex(64 * 1024);
    client.write_all(request).await.unwrap();
    let reader = async {
        let mut response = Vec::new();
        client.read_to_end(&mut response).await.unwrap();
        String::from_utf8(response).unwrap()
    };
    let (response, upgraded) = tokio::join!(reader, ingress.accept(server, peer, connection(1)));
    assert!(upgraded.unwrap().is_none());
    response
}

fn initialize_session(console: &Console, identity: &Identity, node: &Runtime) -> String {
    let reply = console
        .dispatch(
            &Method::POST,
            "/api/initialize",
            &json!({
                "token": identity.initialization_token(),
                "password": "development-password",
            }),
            crate::console::tests::client(""),
            now_ms().unwrap(),
            Some(node),
        )
        .unwrap();
    assert_eq!(reply.status, StatusCode::OK);
    reply.cookie.expect("session cookie")
}

#[tokio::test]
async fn console_http_accepts_session_cookie_across_multiple_cookie_headers() {
    let dir = tempfile::tempdir().unwrap();
    let identity = Identity::generate().unwrap();
    let console = open(
        &dir.path().join("node.sqlite"),
        &identity,
        &Policy::default(),
    );
    let node = Runtime::default();
    let session = initialize_session(&console, &identity, &node);

    let split_cookie = format!(
        "GET /api/session HTTP/1.1\r\nHost: node.example\r\nCookie: other=1\r\nCookie: {COOKIE}={session}\r\n\r\n"
    );
    let response = raw_console_http(console.clone(), node.clone(), split_cookie.as_bytes()).await;
    assert!(response.starts_with("HTTP/1.1 200 OK\r\n"), "{response}");

    let mut non_utf8_then_valid =
        b"GET /api/session HTTP/1.1\r\nHost: node.example\r\nCookie: bad=\xff\r\nCookie: ".to_vec();
    non_utf8_then_valid.extend_from_slice(format!("{COOKIE}={session}\r\n\r\n").as_bytes());
    let response = raw_console_http(console, node, &non_utf8_then_valid).await;
    assert!(response.starts_with("HTTP/1.1 200 OK\r\n"), "{response}");
}

#[tokio::test]
async fn console_http_rejects_duplicate_and_non_utf8_mutation_headers() {
    let dir = tempfile::tempdir().unwrap();
    let identity = Identity::generate().unwrap();
    let console = open(
        &dir.path().join("node.sqlite"),
        &identity,
        &Policy::default(),
    );
    let node = Runtime::default();
    let session = initialize_session(&console, &identity, &node);

    let dup_origin = format!(
        "POST /api/credentials HTTP/1.1\r\nHost: node.example\r\nOrigin: https://node.example\r\nOrigin: https://evil.example\r\nContent-Type: application/json\r\nCookie: {COOKIE}={session}\r\nContent-Length: 2\r\n\r\n{{}}"
    );
    let response = raw_console_http(console.clone(), node.clone(), dup_origin.as_bytes()).await;
    assert!(
        response.starts_with("HTTP/1.1 403 Forbidden\r\n")
            && response.contains("cross_site_request"),
        "{response}"
    );

    let dup_fetch_site = format!(
        "POST /api/credentials HTTP/1.1\r\nHost: node.example\r\nOrigin: https://node.example\r\nSec-Fetch-Site: same-origin\r\nSec-Fetch-Site: cross-site\r\nContent-Type: application/json\r\nCookie: {COOKIE}={session}\r\nContent-Length: 2\r\n\r\n{{}}"
    );
    let response = raw_console_http(console.clone(), node.clone(), dup_fetch_site.as_bytes()).await;
    assert!(
        response.starts_with("HTTP/1.1 403 Forbidden\r\n")
            && response.contains("cross_site_request"),
        "{response}"
    );

    let non_utf8_origin = b"POST /api/enrollments HTTP/1.1\r\nHost: node.example\r\nOrigin: \xff\r\nContent-Type: application/json\r\nContent-Length: 2\r\n\r\n{}";
    let response = raw_console_http(console.clone(), node.clone(), non_utf8_origin).await;
    assert!(
        response.starts_with("HTTP/1.1 403 Forbidden\r\n")
            && response.contains("cross_site_request"),
        "{response}"
    );

    let non_utf8_fetch_site = b"POST /api/enrollments HTTP/1.1\r\nHost: node.example\r\nSec-Fetch-Site: \xff\r\nContent-Type: application/json\r\nContent-Length: 2\r\n\r\n{}";
    let response = raw_console_http(console.clone(), node.clone(), non_utf8_fetch_site).await;
    assert!(
        response.starts_with("HTTP/1.1 403 Forbidden\r\n")
            && response.contains("cross_site_request"),
        "{response}"
    );

    let dup_content_type = b"POST /api/enrollments HTTP/1.1\r\nHost: node.example\r\nContent-Type: application/json\r\nContent-Type: text/plain\r\nContent-Length: 2\r\n\r\n{}";
    let response = raw_console_http(console.clone(), node.clone(), dup_content_type).await;
    assert!(
        response.starts_with("HTTP/1.1 415 Unsupported Media Type\r\n")
            && response.contains("json_required"),
        "{response}"
    );

    let mixed_case_json = b"POST /api/enrollments HTTP/1.1\r\nHost: node.example\r\nContent-Type: Application/JSON; charset=utf-8\r\nContent-Length: 2\r\n\r\n{}";
    let response = raw_console_http(console, node, mixed_case_json).await;
    assert!(
        response.starts_with("HTTP/1.1 400 Bad Request\r\n")
            && response.contains("invalid_request"),
        "{response}"
    );
}
