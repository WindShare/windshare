use super::{FailureEndpoint, FailureInbox, StartupFailure};

#[test]
fn one_invocation_cannot_consume_another_invocations_error() {
    let dir = tempfile::tempdir_in("/tmp").unwrap();
    let first = FailureEndpoint::new();
    let second = FailureEndpoint::new();
    let inbox = FailureInbox::bind(dir.path(), first).unwrap();
    let other = FailureInbox::bind(dir.path(), second).unwrap();
    assert!(inbox.receive().is_none());
    let failure = StartupFailure::Listener("socket failed".into());
    first.send(dir.path(), &failure).unwrap();
    assert!(other.receive().is_none());
    assert_eq!(inbox.receive(), Some(failure));
    assert!(inbox.receive().is_none());
    drop(inbox);
    assert!(!first.path(dir.path()).exists());
    assert!(
        first
            .send(dir.path(), &StartupFailure::Application("too late".into()))
            .is_err()
    );
    assert!(other.receive().is_none());
}
