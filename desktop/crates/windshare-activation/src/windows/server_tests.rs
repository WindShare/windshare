use super::{Scope, pipe::Pipe};
use crate::{
    IntentId, Phase, Reply, Request,
    server::{ExchangeFailure, Server, exchange},
    transport::{AcceptOutcome, Channel, Transport},
};
use std::time::{Duration, Instant};

const RECOVERY_TIMEOUT: Duration = Duration::from_secs(2);
const RECONNECT_INTERVAL: Duration = Duration::from_millis(5);
const STALLED_READ_TIMEOUT: Duration = Duration::from_millis(40);

fn start_probe_server(scope: &Scope, pipe: Pipe) -> (Server, IntentId) {
    let instance = IntentId::new();
    let server = Server::spawn_with_listener(scope.clone(), pipe, move |request| {
        assert!(matches!(request, Request::Probe));
        Reply::Status {
            instance,
            phase: Phase::Running,
        }
    })
    .unwrap();
    (server, instance)
}

fn assert_next_probe(scope: &Scope, instance: IntentId) {
    let deadline = Instant::now() + RECOVERY_TIMEOUT;
    let reply = loop {
        match exchange(scope, &Request::Probe, deadline) {
            Ok(reply) => break reply,
            Err(ExchangeFailure::NotConnected(error)) if Instant::now() < deadline => {
                // A busy instance is expected during disconnect. The pipe name must stay bound.
                assert_eq!(
                    error.downcast_ref::<windows::core::Error>().unwrap().code(),
                    windows::Win32::Foundation::ERROR_PIPE_BUSY.to_hresult()
                );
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
fn listener_recovers_when_client_disconnects_before_accept() {
    let scope = Scope::named(&uuid::Uuid::new_v4().to_string()).unwrap();
    let pipe = scope.bind_owner().unwrap();
    // Seed the failed instance before the worker runs, without a scheduling race.
    drop(Pipe::connect(&scope.pipe).unwrap());
    let (_server, instance) = start_probe_server(&scope, pipe);
    assert_next_probe(&scope, instance);
}

#[test]
fn acknowledged_client_can_keep_its_handle_open_during_the_next_exchange() {
    let scope = Scope::named(&uuid::Uuid::new_v4().to_string()).unwrap();
    let (_server, instance) = start_probe_server(&scope, scope.bind_owner().unwrap());
    let client = Pipe::connect(&scope.pipe).unwrap();
    let deadline = Instant::now() + RECOVERY_TIMEOUT;
    client.send(&Request::Probe, deadline).unwrap();
    let reply: Reply = client.receive(deadline).unwrap();
    assert!(matches!(reply, Reply::Status { instance: id, .. } if id == instance));
    client.send(&(), deadline).unwrap();

    assert_next_probe(&scope, instance);
    drop(client);
}

#[test]
fn malformed_request_releases_the_pipe_even_if_the_client_stays_open() {
    let scope = Scope::named(&uuid::Uuid::new_v4().to_string()).unwrap();
    let (_server, instance) = start_probe_server(&scope, scope.bind_owner().unwrap());
    let client = Pipe::connect(&scope.pipe).unwrap();
    // An ACK in place of the request fails decoding without waiting for the deadline.
    client.send(&(), Instant::now() + RECOVERY_TIMEOUT).unwrap();
    assert_next_probe(&scope, instance);
    drop(client);
}

#[test]
fn timed_out_client_cannot_hold_the_listener_or_write_to_the_next_session() {
    let scope = Scope::named(&uuid::Uuid::new_v4().to_string()).unwrap();
    let mut listener = scope.bind_owner().unwrap();
    let client = Pipe::connect(&scope.pipe).unwrap();
    let deadline = Instant::now() + RECOVERY_TIMEOUT;
    let AcceptOutcome::Accepted(session) = scope.accept(&mut listener, deadline) else {
        panic!("expected the waiting client");
    };
    let error = session
        .receive::<Request>(Instant::now() + STALLED_READ_TIMEOUT)
        .unwrap_err();
    assert!(Instant::now() < deadline);
    assert_eq!(
        error.downcast_ref::<windows::core::Error>().unwrap().code(),
        windows::Win32::Foundation::ERROR_TIMEOUT.to_hresult()
    );
    scope.end_session(session).unwrap();

    let (_server, instance) = start_probe_server(&scope, listener);
    assert!(client.send(&Request::Probe, deadline).is_err());
    assert_next_probe(&scope, instance);
}
