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

#[test]
fn split_cookies_preserve_the_first_session_across_unrelated_fields() {
    let mut headers = HeaderMap::new();
    headers.append(header::COOKIE, header::HeaderValue::from_static("other=1"));
    headers.append(
        header::COOKIE,
        header::HeaderValue::from_bytes(b"bad=\xff").unwrap(),
    );
    assert_eq!(session_cookie(&headers), None);
    for value in ["first", "second"] {
        headers.append(header::COOKIE, format!("{COOKIE}={value}").parse().unwrap());
        assert_eq!(session_cookie(&headers), Some("first"));
    }
}

#[test]
fn malformed_singletons_are_distinct_from_missing_headers_and_keep_csrf_precedence() {
    let origin = "https://node.example";
    let check = |headers: &HeaderMap, path: &str| {
        validate_mutation(headers, path, origin, crate::test_support::connection(1))
    };
    let mut headers = HeaderMap::new();
    headers.append(
        header::CONTENT_TYPE,
        header::HeaderValue::from_static("application/json"),
    );
    assert_eq!(check(&headers, "/api/enrollments"), Ok(()));
    for name in ["origin", "sec-fetch-site", "content-type"] {
        let mut malformed = headers.clone();
        malformed.insert(name, header::HeaderValue::from_bytes(b"\xff").unwrap());
        assert_eq!(
            single_header(&malformed, name),
            Err(InvalidHeader::InvalidText)
        );
        let expected = if name == "content-type" {
            ConsoleError::new(415, "json_required")
        } else {
            ConsoleError::forbidden("cross_site_request")
        };
        assert_eq!(
            check(&malformed, "/api/enrollments"),
            Err(expected),
            "{name}"
        );
    }
    headers.append(
        header::CONTENT_TYPE,
        header::HeaderValue::from_static("text/plain"),
    );
    assert_eq!(
        single_header(&headers, "content-type"),
        Err(InvalidHeader::Duplicate)
    );
    assert_eq!(
        check(&headers, "/api/credentials"),
        Err(ConsoleError::forbidden("origin_required"))
    );
    headers.insert(
        header::ORIGIN,
        header::HeaderValue::from_static("https://other.example"),
    );
    assert_eq!(
        check(&headers, "/api/credentials"),
        Err(ConsoleError::forbidden("cross_site_request"))
    );
}
