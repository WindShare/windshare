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
        assert!(console.0.password_gate.try_lock().is_err());
    }
    let _gate = tokio::time::timeout(HTTP_REQUEST_TIMEOUT, console.0.password_gate.lock())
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
