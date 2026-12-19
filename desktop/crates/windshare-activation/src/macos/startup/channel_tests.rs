use super::{FailureEndpoint, FailureInbox, MAX_FAILURE_BYTES};

#[test]
fn one_invocation_cannot_consume_another_invocations_error() {
    let dir = tempfile::tempdir_in("/tmp").unwrap();
    let first = FailureEndpoint::new();
    let second = FailureEndpoint::new();
    let inbox = FailureInbox::bind(dir.path(), first).unwrap();
    let other = FailureInbox::bind(dir.path(), second).unwrap();
    assert!(inbox.receive().is_none());
    first.send(dir.path(), "socket failed").unwrap();
    assert!(other.receive().is_none());
    assert_eq!(inbox.receive().as_deref(), Some("socket failed"));
    assert!(inbox.receive().is_none());
    drop(inbox);
    assert!(!first.path(dir.path()).exists());
    assert!(first.send(dir.path(), "too late").is_err());
    assert!(other.receive().is_none());
}

#[test]
fn long_errors_fit_one_datagram_without_splitting_a_character() {
    let dir = tempfile::tempdir_in("/tmp").unwrap();
    let launcher = FailureEndpoint::new();
    let inbox = FailureInbox::bind(dir.path(), launcher).unwrap();
    let message = "错误".repeat(MAX_FAILURE_BYTES);
    launcher.send(dir.path(), &message).unwrap();
    let received = inbox.receive().unwrap();
    assert!(message.starts_with(&received));
    assert!(received.len() <= MAX_FAILURE_BYTES);
    assert!(received.len() + "错".len() > MAX_FAILURE_BYTES);
}
