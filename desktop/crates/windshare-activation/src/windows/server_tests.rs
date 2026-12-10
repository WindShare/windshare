use super::{Scope, pipe::Pipe};
use crate::{
    IntentId, Phase, Reply, Request,
    server::{ExchangeFailure, Server, exchange},
};
use std::time::{Duration, Instant};

const RECOVERY_TIMEOUT: Duration = Duration::from_secs(2);
const RECONNECT_INTERVAL: Duration = Duration::from_millis(5);

#[test]
fn listener_recovers_when_client_disconnects_before_accept() {
    let scope = Scope::named(&uuid::Uuid::new_v4().to_string()).unwrap();
    let pipe = Pipe::listen(&scope.pipe, &scope.sid).unwrap();
    // Seed the failed instance before the worker runs, without a scheduling race.
    drop(Pipe::connect(&scope.pipe).unwrap());
    let instance = IntentId::new();
    let _server = Server::spawn_with_listener(scope.clone(), Some(pipe), move |request| {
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
