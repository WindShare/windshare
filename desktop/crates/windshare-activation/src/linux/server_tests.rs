use super::{Scope, socket::Connection, socket::Listener};
use crate::{
    IntentId, Phase, Reply, Request,
    server::{ExchangeFailure, Server, exchange},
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
