use super::*;
use std::{cell::RefCell, rc::Rc};
use windshare_relay_core::access::{Attribution, RegistrationDecision, RegistrationRequest};
use windshare_relay_core::error_frame::{ErrorFrame, RetryAfter};
use windshare_relay_core::observation::{Observation, Observer, RelayDecision};

#[derive(Clone, Default)]
struct TraceLog(Rc<RefCell<Vec<Observation>>>);

impl Observer for TraceLog {
    fn observe(&mut self, observation: Observation) {
        self.0.borrow_mut().push(observation);
    }
}

impl TraceLog {
    fn count(&self, target: ConnectionRef, decision: RelayDecision) -> usize {
        self.0
            .borrow()
            .iter()
            .filter(|obs| {
                matches!(
                    obs,
                    Observation::Relay {
                        connection: Some(conn),
                        decision: observed,
                        ..
                    } if *conn == target && *observed == decision
                )
            })
            .count()
    }
}

#[test]
fn registration_waiting_on_access_keeps_its_original_deadline_and_blocks_reentry() {
    let f = Fixture::new();
    let mut host = Memory::new(&f);
    let trace = TraceLog::default();
    let mut runtime =
        Runtime::restore(&mut host, f.identity(1), Recovery::New, trace.clone()).unwrap();
    host.live.insert(connection(1));
    runtime
        .event(&mut host, Input::Connected(connection(1)))
        .unwrap();
    let deadline = runtime.live_deadline().unwrap();
    let request =
        RegistrationRequest::from_frame(connection(1), &f.frame("registerInitB64")).unwrap();
    host.time.0 += 1;
    assert!(runtime.begin_registration(&mut host, &request).unwrap());
    assert_eq!(runtime.live_deadline(), Some(deadline));

    // A second REGISTER_INIT while policy I/O is in flight closes the socket
    // once without redundant Disconnect traces or concurrent authorization work.
    let duplicate =
        RegistrationRequest::from_frame(connection(1), &f.frame("registerInitB64")).unwrap();
    assert!(!runtime.begin_registration(&mut host, &duplicate).unwrap());
    assert!(!host.live.contains(&connection(1)));

    // Late resolution of the superseded authorization and a racing websocket_close
    // do not re-close the socket, emit error frames, or log phantom disconnects.
    let stale_refusal = request.resolve(RegistrationDecision::SERVICE_UNAVAILABLE, host.time);
    runtime
        .event(&mut host, Input::Register(stale_refusal))
        .unwrap();
    runtime
        .event(&mut host, Input::Disconnected(connection(1)))
        .unwrap();
    assert!(!host.sent.iter().any(|(target, _)| *target == connection(1)));
    assert_eq!(
        host.closes.iter().filter(|&&c| c == connection(1)).count(),
        1
    );
    assert_eq!(trace.count(connection(1), RelayDecision::Closing), 1);
    assert_eq!(trace.count(connection(1), RelayDecision::Disconnected), 0);

    // A fresh connection keeps its original deadline until authorization resolves.
    host.live.insert(connection(2));
    runtime
        .event(&mut host, Input::Connected(connection(2)))
        .unwrap();
    let second_deadline = runtime.live_deadline().unwrap();
    let second =
        RegistrationRequest::from_frame(connection(2), &f.frame("registerInitB64")).unwrap();
    assert!(runtime.begin_registration(&mut host, &second).unwrap());
    assert_eq!(runtime.live_deadline(), Some(second_deadline));

    host.time = UnixMillis(second_deadline.0 - 1);
    let decision = RegistrationDecision::Granted(Attribution::Anonymous);
    let granted = second.resolve(decision, host.time);
    runtime.event(&mut host, Input::Register(granted)).unwrap();
    assert!(host.seed.is_none());
    assert!(host.live.contains(&connection(2)));
}

#[test]
fn late_register_after_peer_disconnect_or_timeout_emits_no_extra_close_or_disconnect() {
    let f = Fixture::new();

    // 1) Peer disconnects while registration policy is in flight.
    let mut host = Memory::new(&f);
    let trace = TraceLog::default();
    let mut runtime =
        Runtime::restore(&mut host, f.identity(1), Recovery::New, trace.clone()).unwrap();
    host.live.insert(connection(1));
    runtime
        .event(&mut host, Input::Connected(connection(1)))
        .unwrap();
    let request =
        RegistrationRequest::from_frame(connection(1), &f.frame("registerInitB64")).unwrap();
    assert!(runtime.begin_registration(&mut host, &request).unwrap());
    runtime
        .event(&mut host, Input::Disconnected(connection(1)))
        .unwrap();
    let stale_refusal = request.resolve(RegistrationDecision::SERVICE_UNAVAILABLE, host.time);
    runtime
        .event(&mut host, Input::Register(stale_refusal))
        .unwrap();
    assert!(!host.live.contains(&connection(1)));
    assert!(!host.sent.iter().any(|(target, _)| *target == connection(1)));
    assert_eq!(
        host.closes.iter().filter(|&&c| c == connection(1)).count(),
        1
    );
    assert_eq!(trace.count(connection(1), RelayDecision::Closing), 1);
    assert_eq!(trace.count(connection(1), RelayDecision::Disconnected), 1);

    // 2) First-frame deadline expires while registration policy is in flight.
    let mut host = Memory::new(&f);
    let trace = TraceLog::default();
    let mut runtime =
        Runtime::restore(&mut host, f.identity(1), Recovery::New, trace.clone()).unwrap();
    host.live.insert(connection(1));
    runtime
        .event(&mut host, Input::Connected(connection(1)))
        .unwrap();
    let deadline = runtime.live_deadline().unwrap();
    let request =
        RegistrationRequest::from_frame(connection(1), &f.frame("registerInitB64")).unwrap();
    assert!(runtime.begin_registration(&mut host, &request).unwrap());
    host.time = deadline;
    runtime.event(&mut host, Input::Tick).unwrap();
    let stale_grant = request.resolve(
        RegistrationDecision::Granted(Attribution::Anonymous),
        host.time,
    );
    runtime
        .event(&mut host, Input::Register(stale_grant))
        .unwrap();
    assert!(!host.live.contains(&connection(1)));
    assert!(!host.sent.iter().any(|(target, _)| *target == connection(1)));
    assert_eq!(
        host.closes.iter().filter(|&&c| c == connection(1)).count(),
        1
    );
    assert_eq!(trace.count(connection(1), RelayDecision::Closing), 1);
    assert_eq!(trace.count(connection(1), RelayDecision::Disconnected), 0);
}

#[test]
fn established_control_violation_closes_once_without_duplicate_disconnect_traces() {
    let f = Fixture::new();
    let mut host = Memory::new(&f);
    let trace = TraceLog::default();
    let mut runtime =
        Runtime::restore(&mut host, f.identity(1), Recovery::New, trace.clone()).unwrap();
    host.live.insert(connection(1));
    runtime
        .event(&mut host, Input::Connected(connection(1)))
        .unwrap();
    let request =
        RegistrationRequest::from_frame(connection(1), &f.frame("registerInitB64")).unwrap();
    assert!(runtime.begin_registration(&mut host, &request).unwrap());
    let grant = request.resolve(
        RegistrationDecision::Granted(Attribution::Anonymous),
        host.time,
    );
    runtime.event(&mut host, Input::Register(grant)).unwrap();
    for key in ["registerProofB64", "descriptorUploadB64"] {
        runtime
            .event(
                &mut host,
                Input::Control {
                    connection: connection(1),
                    frame: &f.frame(key),
                },
            )
            .unwrap();
    }
    assert!(host.live.contains(&connection(1)));

    // Truncated DeliveryConsumed frame fails closed via kernel Output::Close.
    runtime
        .event(
            &mut host,
            Input::Control {
                connection: connection(1),
                frame: b"WS2B",
            },
        )
        .unwrap();
    // A subsequent websocket_close callback must remain idempotent.
    runtime
        .event(&mut host, Input::Disconnected(connection(1)))
        .unwrap();
    assert!(!host.live.contains(&connection(1)));
    assert_eq!(
        host.closes.iter().filter(|&&c| c == connection(1)).count(),
        1
    );
    assert_eq!(trace.count(connection(1), RelayDecision::Closing), 1);
    assert_eq!(trace.count(connection(1), RelayDecision::Disconnected), 1);
}

#[test]
fn established_connection_cannot_begin_registration() {
    let f = Fixture::new();
    let mut host = Memory::new(&f);
    let mut runtime = host.restore(1).unwrap();
    host.registered(&mut runtime, &f);

    let duplicate =
        RegistrationRequest::from_frame(connection(1), &f.frame("registerInitB64")).unwrap();
    assert!(!runtime.begin_registration(&mut host, &duplicate).unwrap());
    assert!(!host.live.contains(&connection(1)));
}

#[test]
fn credential_follows_reservation_and_recovered_grace_until_lapse() {
    let f = Fixture::new();
    let mut host = Memory::new(&f);
    let mut runtime = host.restore(1).unwrap();
    let credential = [7; 16];
    let grant = RegistrationDecision::Granted(Attribution::Credential {
        principal: [6; 16],
        credential,
    });
    host.open(&mut runtime, 1);
    control(
        &mut runtime,
        &mut host,
        connection(1),
        &f.frame("registerInitB64"),
        grant,
    )
    .unwrap();
    assert!(host.stored.is_none());
    assert_eq!(runtime.registration_credential(host.time), Some(credential));
    for key in ["registerProofB64", "descriptorUploadB64"] {
        host.frame(&mut runtime, &f, 1, key);
    }
    assert_eq!(runtime.registration_credential(host.time), Some(credential));
    host.close(connection(1)).unwrap();
    runtime
        .event(&mut host, Input::Disconnected(connection(1)))
        .unwrap();
    let mut restored = host.restore(2).unwrap();
    assert_eq!(
        restored.registration_credential(host.time),
        Some(credential)
    );
    host.time = restored.deadline().unwrap();
    assert_eq!(restored.registration_credential(host.time), None);
    restored.event(&mut host, Input::Tick).unwrap();
    assert_eq!(restored.registration_credential(host.time), None);
    assert!(host.stored.is_none());
}

#[test]
fn access_failure_is_retryable_without_claiming_sender_ownership() {
    let f = Fixture::new();
    let mut host = Memory::new(&f);
    let mut runtime = host.restore(1).unwrap();
    host.open(&mut runtime, 1);
    control(
        &mut runtime,
        &mut host,
        connection(1),
        &f.frame("registerInitB64"),
        RegistrationDecision::SERVICE_UNAVAILABLE,
    )
    .unwrap();
    assert!(host.stored.is_none());
    assert!(host.sent.iter().any(|(_, bytes)| bytes
        == &ErrorFrame::AccessUnavailable(RetryAfter::from_millis(1_000).unwrap()).encode()));
}
