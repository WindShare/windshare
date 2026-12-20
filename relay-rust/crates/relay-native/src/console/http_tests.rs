use super::*;
use crate::{
    config::HTTP_REQUEST_TIMEOUT,
    console::tests::open,
    node::{Identity, Runtime, access::Policy},
};
use futures_util::FutureExt;

#[tokio::test]
async fn dropped_request_leaves_only_password_operations_serialized_until_worker_exits() {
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
            &node,
        )
    };

    // Hold the first database access so the blocking worker cannot finish
    // before we drop its HTTP future, regardless of thread scheduling.
    {
        let _db = console.lock_db().unwrap();
        assert!(post("/api/login?from=test").now_or_never().is_none());
        assert!(console.0.password_gate.try_acquire().is_none());
    }
    let _permit = tokio::time::timeout(
        HTTP_REQUEST_TIMEOUT,
        console.0.password_gate.acquire_for_test(),
    )
    .await
    .unwrap();
    let session = console.run(
        Route::new(Method::GET, "/api/session".parse().unwrap()),
        json!({}),
        String::new(),
        &node,
    );
    let reply = tokio::time::timeout(HTTP_REQUEST_TIMEOUT, session)
        .await
        .unwrap()
        .unwrap();
    assert_eq!(reply.body["error"], "uninitialized");
}

#[tokio::test]
async fn queued_password_request_cancels_without_spawning_worker_when_dropped() {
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

    let permit = console.0.password_gate.acquire_for_test().await;
    let queued = console.run(
        Route::new(Method::POST, "/api/login".parse().unwrap()),
        json!({"password": "wrong"}),
        String::new(),
        &node,
    );
    assert!(queued.now_or_never().is_none());
    drop(permit);

    // If a worker had been spawned, it would have recorded a login attempt.
    let _settled = tokio::time::timeout(
        HTTP_REQUEST_TIMEOUT,
        console.0.password_gate.acquire_for_test(),
    )
    .await
    .unwrap();
    let attempts: u32 = console
        .lock_db()
        .unwrap()
        .query_row("SELECT count(*) FROM console_attempts", [], |row| {
            row.get(0)
        })
        .unwrap();
    assert_eq!(attempts, 0);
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
            &node,
        );
        assert!(init.now_or_never().is_none());
        assert!(console.0.password_gate.try_acquire().is_none());
    }
    let _settled = tokio::time::timeout(
        HTTP_REQUEST_TIMEOUT,
        console.0.password_gate.acquire_for_test(),
    )
    .await
    .unwrap();
    let session = console
        .run(
            Route::new(Method::GET, "/api/session".parse().unwrap()),
            json!({}),
            String::new(),
            &node,
        )
        .await
        .unwrap();
    assert_eq!(session.body["error"], "uninitialized");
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
            &node,
        );
        assert!(login.now_or_never().is_none());
        assert!(console.0.password_gate.try_acquire().is_none());
    }
    let _settled = tokio::time::timeout(
        HTTP_REQUEST_TIMEOUT,
        console.0.password_gate.acquire_for_test(),
    )
    .await
    .unwrap();
    let attempts: u32 = console
        .lock_db()
        .unwrap()
        .query_row("SELECT count(*) FROM console_attempts", [], |row| {
            row.get(0)
        })
        .unwrap();
    assert_eq!(attempts, 0);
}
