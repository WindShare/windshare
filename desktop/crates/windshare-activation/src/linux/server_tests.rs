use super::Scope;
use crate::{
    IntentId, Phase, Reply, Request,
    server::{ExchangeFailure, Server, exchange},
    transport::AcceptOutcome,
    unix::socket::{Connection, Listener},
};
use std::time::{Duration, Instant};

const RECOVERY_TIMEOUT: Duration = Duration::from_secs(2);
const RECONNECT_INTERVAL: Duration = Duration::from_millis(5);

#[test]
fn listener_recovers_when_client_disconnects_before_sending_request() {
    let dir = tempfile::tempdir().unwrap();
    let scope = Scope::in_dir(dir.path().to_path_buf(), "recover").unwrap();
    let listener = Listener::bind(&scope.socket).unwrap();
    // Seed an abrupt disconnect before the worker begins serving.
    drop(Connection::connect(&scope.socket).unwrap());
    let instance = IntentId::new();
    let _server = Server::spawn_with_listener(scope.clone(), listener, move |request| {
        assert!(matches!(request, Request::Probe));
        Reply::Status {
            instance,
            phase: Phase::Running,
        }
    })
    .unwrap();
    let deadline = Instant::now() + RECOVERY_TIMEOUT;
    let reply = loop {
        match exchange(&scope, &Request::Probe, deadline) {
            Ok(reply) => break reply,
            Err(ExchangeFailure::NotConnected(_)) if Instant::now() < deadline => {
                std::thread::sleep(RECONNECT_INTERVAL);
            }
            Err(error) => panic!("listener did not recover: {error:?}"),
        }
    };
    assert!(
        matches!(reply, Reply::Status { instance: id, phase: Phase::Running } if id == instance)
    );
}

#[test]
fn shutdown_listener_reports_fatal_and_stops_server_without_spinning() {
    let dir = tempfile::tempdir().unwrap();
    let scope = Scope::in_dir(dir.path().to_path_buf(), "fatal").unwrap();
    let listener = Listener::bind(&scope.socket).unwrap();
    // SAFETY: `raw_fd()` belongs to the live `Listener`; `shutdown` marks the
    // socket non-listening without closing the descriptor or risking double-close.
    let rc = unsafe { libc::shutdown(listener.raw_fd(), libc::SHUT_RDWR) };
    assert_eq!(
        rc,
        0,
        "shutdown failed: {}",
        std::io::Error::last_os_error()
    );
    assert!(matches!(
        listener.accept_outcome(Instant::now() + RECOVERY_TIMEOUT),
        AcceptOutcome::Fatal(_)
    ));

    let server = Server::spawn_with_listener(scope.clone(), listener, |_| {
        unreachable!("fatal listener must not serve requests")
    })
    .unwrap();
    let deadline = Instant::now() + RECOVERY_TIMEOUT;
    while scope.socket.exists() && Instant::now() < deadline {
        std::thread::sleep(RECONNECT_INTERVAL);
    }
    // Listener::drop removes the socket file once the worker breaks out on Fatal.
    assert!(
        !scope.socket.exists(),
        "server did not exit and drop listener after fatal accept error"
    );
    drop(server);
}

#[test]
fn non_listening_socket_accept_einval_reports_fatal_and_stops_server() {
    use std::os::unix::{io::FromRawFd, net::UnixListener};

    let dir = tempfile::tempdir().unwrap();
    let scope = Scope::in_dir(dir.path().to_path_buf(), "einval").unwrap();
    std::fs::write(&scope.socket, b"").unwrap();
    // SAFETY: creates a fresh, owned AF_UNIX descriptor that is immediately
    // transferred to `UnixListener` so it is closed exactly once on drop.
    let raw_fd = unsafe {
        libc::socket(
            libc::AF_UNIX,
            libc::SOCK_STREAM | libc::SOCK_NONBLOCK | libc::SOCK_CLOEXEC,
            0,
        )
    };
    assert!(
        raw_fd >= 0,
        "socket() failed: {}",
        std::io::Error::last_os_error()
    );
    // SAFETY: `raw_fd` is a freshly created owned socket descriptor.
    let unix_listener = unsafe { UnixListener::from_raw_fd(raw_fd) };
    let listener = Listener::from_raw_for_test(unix_listener, scope.socket.clone());

    assert!(matches!(
        listener.accept_outcome(Instant::now() + RECOVERY_TIMEOUT),
        AcceptOutcome::Fatal(_)
    ));

    let server = Server::spawn_with_listener(scope.clone(), listener, |_| {
        unreachable!("non-listening socket must not serve requests")
    })
    .unwrap();
    let deadline = Instant::now() + RECOVERY_TIMEOUT;
    while scope.socket.exists() && Instant::now() < deadline {
        std::thread::sleep(RECONNECT_INTERVAL);
    }
    assert!(
        !scope.socket.exists(),
        "server did not exit and drop non-listening socket on accept EINVAL"
    );
    drop(server);
}
