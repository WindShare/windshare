use super::*;
use crate::transport::Channel;
use crate::{Activation, DispatchAck, InstallChannel, IntentId, Phase, Reply, Request, Server};
use std::{
    sync::{Arc, Mutex},
    time::{Duration, Instant},
};

fn isolated_scope() -> Scope {
    Scope::named(&uuid::Uuid::new_v4().to_string()).unwrap()
}

#[test]
fn channel_scopes_keep_development_and_release_isolated() {
    let development = Scope::for_channel(InstallChannel::Development).unwrap();
    let release = Scope::for_channel(InstallChannel::Release).unwrap();
    assert_eq!(development.sid, release.sid);
    assert_ne!(development.pipe, release.pipe);
    assert!(development.pipe.contains(".development."));
    assert!(release.pipe.contains(".release."));
}

#[test]
fn instance_election_is_exclusive_until_owner_drops() {
    let scope = isolated_scope();
    let owner = scope.elect().unwrap().unwrap();
    let contender = scope.clone();
    assert!(
        !std::thread::spawn(move || contender.elect().unwrap().is_some())
            .join()
            .unwrap()
    );
    drop(owner);
    assert!(
        std::thread::spawn(move || scope.elect().unwrap().is_some())
            .join()
            .unwrap()
    );
}

#[test]
fn pipe_exchanges_bound_session_identity_and_preserve_retried_intent() {
    let scope = isolated_scope();
    let _owner = scope.elect().unwrap().unwrap();
    let instance = IntentId::new();
    let received = Arc::new(Mutex::new(Vec::new()));
    let capture = received.clone();
    let _server = Server::start(scope.clone(), move |request| match request {
        Request::Probe => Reply::Status {
            instance,
            phase: Phase::Running,
        },
        Request::Activate {
            instance: target,
            activation,
            ..
        } => {
            assert_eq!(target, instance);
            capture.lock().unwrap().push(activation);
            Reply::Accepted { instance }
        }
    })
    .unwrap();
    let deadline = Instant::now() + Duration::from_secs(3);
    assert!(
        matches!(crate::server::exchange(&scope, &Request::Probe, deadline).unwrap(), Reply::Status { instance: id, .. } if id == instance)
    );
    // Reconnection may land in the brief listener replacement interval.
    let activation = Activation::ShareSelection(crate::ShareIntent::new(
        crate::EntrySource::FileManager,
        vec![std::env::current_dir().unwrap().join("原生.txt")],
    ));
    for _ in 0..2 {
        let scope = scope.clone();
        let activation = activation.clone();
        std::thread::spawn(move || {
            crate::deliver(
                &scope,
                &activation,
                None,
                crate::OwnerLaunch::new(std::path::Path::new("must-not-launch")),
            )
        })
        .join()
        .unwrap()
        .unwrap();
    }
    assert_eq!(
        *received.lock().unwrap(),
        vec![activation.clone(), activation]
    );
}

#[test]
fn accept_timeouts_preserve_the_listener_for_a_later_client() {
    let scope = isolated_scope();
    let server = pipe::Pipe::listen(&scope.pipe, &scope.sid).unwrap();
    for _ in 0..3 {
        let error = server.accept(Instant::now()).unwrap_err();
        assert_eq!(
            error.code(),
            windows::Win32::Foundation::ERROR_TIMEOUT.to_hresult()
        );
    }
    let client = pipe::Pipe::connect(&scope.pipe).unwrap();
    let deadline = Instant::now() + crate::server::EXCHANGE_TIMEOUT;
    server.accept(deadline).unwrap();
    client.send(&Request::Probe, deadline).unwrap();
    assert!(matches!(server.receive(deadline).unwrap(), Request::Probe));
}

#[test]
fn an_incomplete_client_cannot_hold_the_listener_forever() {
    let scope = isolated_scope();
    let server = pipe::Pipe::listen(&scope.pipe, &scope.sid).unwrap();
    let client = std::thread::spawn(move || pipe::Pipe::connect(&scope.pipe).unwrap());
    server
        .accept(Instant::now() + Duration::from_secs(1))
        .unwrap();
    let _client = client.join().unwrap();
    let started = Instant::now();
    assert!(
        server
            .receive::<Request>(started + Duration::from_millis(40))
            .is_err()
    );
    assert!(started.elapsed() < Duration::from_secs(1));
}

#[test]
fn dispatch_receive_transfers_envelope_for_in_place_cold_start_election() {
    let scope = isolated_scope();
    let endpoint = uuid::Uuid::new_v4().to_string();
    let server_pipe =
        pipe::Pipe::listen(&scope.dispatch_pipe(&endpoint).unwrap(), &scope.sid).unwrap();
    let expected = crate::DispatchEnvelope {
        activation: Activation::ShareSelection(crate::ShareIntent::new(
            crate::EntrySource::FileManager,
            vec![std::env::current_dir().unwrap().join("原生.txt")],
        )),
        activation_token: None,
    };
    let sender_envelope = expected.clone();
    let sender = std::thread::spawn(move || {
        let deadline = Instant::now() + Duration::from_secs(2);
        server_pipe.accept(deadline).unwrap();
        server_pipe.send(&sender_envelope, deadline).unwrap();
        let ack: DispatchAck = server_pipe.receive(deadline).unwrap();
        assert_eq!(ack, DispatchAck::Accepted);
        server_pipe.send(&(), deadline).unwrap();
    });

    let actual = dispatch::receive_in_scope(&scope, &endpoint).unwrap();
    sender.join().unwrap();
    assert_eq!(actual, expected);
    // Cold-start `--dispatch` now elects in-place instead of spawning a second owner.
    let _owner = scope
        .elect()
        .unwrap()
        .expect("cold-start dispatch receiver should elect in-place");
}

#[test]
fn dispatch_receive_rejects_invalid_selection_with_explicit_error() {
    let scope = isolated_scope();
    let endpoint = uuid::Uuid::new_v4().to_string();
    let server_pipe =
        pipe::Pipe::listen(&scope.dispatch_pipe(&endpoint).unwrap(), &scope.sid).unwrap();
    let invalid = crate::DispatchEnvelope {
        activation: Activation::ShareSelection(crate::ShareIntent::new(
            crate::EntrySource::FileManager,
            vec![std::path::PathBuf::from("relative-invalid-path")],
        )),
        activation_token: None,
    };
    let sender = std::thread::spawn(move || {
        let deadline = Instant::now() + Duration::from_secs(2);
        server_pipe.accept(deadline).unwrap();
        server_pipe.send(&invalid, deadline).unwrap();
        let ack: DispatchAck = server_pipe.receive(deadline).unwrap();
        match ack {
            DispatchAck::Rejected(message) => {
                assert!(
                    message.contains("absolute"),
                    "expected validation reason in rejection, got: {message}"
                );
            }
            DispatchAck::Accepted => panic!("invalid selection must not be accepted"),
        }
    });

    assert!(dispatch::receive_in_scope(&scope, &endpoint).is_err());
    sender.join().unwrap();
}

#[test]
fn owner_command_passes_compact_flag_only_when_requested() {
    let executable = std::path::Path::new(r"C:\Program Files\WindShare\windshare.exe");
    let regular = dispatch::owner_command(crate::OwnerLaunch::new(executable));
    assert_eq!(regular.get_program(), executable.as_os_str());
    assert!(regular.get_args().next().is_none());

    let compact = dispatch::owner_command(crate::OwnerLaunch::new(executable).with_compact(true));
    assert_eq!(compact.get_program(), executable.as_os_str());
    let args: Vec<_> = compact.get_args().collect();
    assert_eq!(args, vec![std::ffi::OsStr::new("--compact")]);
}
