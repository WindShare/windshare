use super::*;
use crate::access::{Attribution, RegistrationDecision, RegistrationRequest};
use crate::{error_frame::ErrorFrame, identifiers::StopId};

const OWNER: Attribution = Attribution::Credential {
    principal: [4; 16],
    credential: [5; 16],
};

fn attributed(f: &Fixture, relay: &mut Relay) -> Record {
    let sender = connection(1);
    let _ = relay.handle(Input::Connected(sender), f.at);
    let request = RegistrationRequest::from_frame(sender, &f.frame("registerInitB64")).unwrap();
    assert_eq!(
        relay.handle(Input::Authorizing(&request), f.at).refusal,
        None
    );
    let step = relay.handle(
        Input::Register(request.resolve(RegistrationDecision::Granted(OWNER), f.at)),
        f.at,
    );
    let _ = relay.handle(
        Input::Challenge {
            request: challenge(&step),
            seed: challenge_seed(f.text("challengeIdB64"), f.text("challengeNonceB64")),
        },
        f.at,
    );
    let _ = f.control(relay, sender, "registerProofB64", f.at);
    let publication = work(&f.control(relay, sender, "descriptorUploadB64", f.at));
    let _ = complete(relay, &publication, f.at);
    next_record(&publication)
}
#[test]
fn unsupported_ingress_replies_and_closes_only_its_source() {
    let f = Fixture::new();
    let mut relay = f.relay();
    for id in [1, 2] {
        let _ = relay.handle(Input::Connected(connection(id)), f.at);
    }
    let step = relay.handle(Input::Unsupported(connection(1)), f.at);
    assert!(step.outputs.iter().any(|output| matches!(
        output,
        Output::Send { connection: target, control: Control::Error(ErrorFrame::UnsupportedMode) }
            if *target == connection(1)
    )));
    assert!(
        step.outputs
            .iter()
            .any(|output| matches!(output, Output::Close(target) if *target == connection(1)))
    );
    let healthy = f.control(&mut relay, connection(2), "registerInitB64", f.at);
    assert!(
        healthy
            .outputs
            .iter()
            .any(|output| matches!(output, Output::ChallengeNeeded(_)))
    );
}

#[test]
fn raw_registration_cannot_bypass_host_authorization() {
    let f = Fixture::new();
    let mut relay = f.relay();
    let sender = connection(1);
    let _ = relay.handle(Input::Connected(sender), f.at);
    let step = relay.handle(
        Input::Control {
            connection: sender,
            frame: &f.frame("registerInitB64"),
        },
        f.at,
    );
    assert!(step.outputs.iter().any(|output| matches!(
        output,
        Output::Send {
            control: Control::Error(ErrorFrame::AccessDenied),
            ..
        }
    )));
    assert!(
        !step
            .outputs
            .iter()
            .any(|output| matches!(output, Output::ChallengeNeeded(_) | Output::Work(_)))
    );
}
#[test]
fn grant_expires_and_cannot_authorize_another_connection_lifetime() {
    let f = Fixture::new();
    let mut relay = f.relay();
    let sender = connection(1);
    let _ = relay.handle(Input::Connected(sender), f.at);
    let request =
        |target| RegistrationRequest::from_frame(target, &f.frame("registerInitB64")).unwrap();
    let expired_request = request(sender);
    assert_eq!(
        relay
            .handle(Input::Authorizing(&expired_request), f.at)
            .refusal,
        None
    );
    let expired = relay.handle(
        Input::Register(
            expired_request.resolve(RegistrationDecision::Granted(OWNER), UnixMillis(0)),
        ),
        f.at,
    );
    assert_eq!(expired.refusal, Some(Error::Unavailable));
    assert!(expired.outputs.iter().any(|output| matches!(
        output,
        Output::Send {
            connection: target,
            control: Control::Error(ErrorFrame::AccessDenied),
        } if *target == sender
    )));
    assert!(relay.observer().0.iter().any(|obs| matches!(
        obs,
        Observation::Relay {
            connection: Some(target),
            decision: RelayDecision::RegistrationRefused(ErrorFrame::AccessDenied),
            ..
        } if *target == sender
    )));
    let wrong = relay.handle(
        Input::Register(request(connection(2)).resolve(RegistrationDecision::Granted(OWNER), f.at)),
        f.at,
    );
    assert_eq!(wrong.refusal, Some(Error::UnknownConnection));
}
#[test]
fn administrator_termination_uses_the_durable_stop_barrier_and_exact_credential() {
    let f = Fixture::new();
    let mut relay = f.relay();
    let record = attributed(&f, &mut relay);
    let restored = Record::decode(record.encode().as_bytes()).unwrap();
    let Record::Published(owner) = restored else {
        panic!("committed registration");
    };
    assert_eq!(owner.route().attribution(), OWNER);
    let wrong = relay.handle(
        Input::Terminate {
            credential: [6; 16],
            stop_id: StopId::new([7; 16]).unwrap(),
        },
        f.at,
    );
    assert!(wrong.outputs.is_empty());
    let intent = work(&relay.handle(
        Input::Terminate {
            credential: [5; 16],
            stop_id: StopId::new([7; 16]).unwrap(),
        },
        f.at,
    ));
    assert!(matches!(next_record(&intent), Record::Stopping(_)));
    assert_eq!(
        Record::decode(next_record(&intent).encode().as_bytes()).unwrap(),
        next_record(&intent)
    );
    let commit = work(&complete(&mut relay, &intent, f.at));
    assert!(matches!(next_record(&commit), Record::Stopped(_)));
    let done = complete(&mut relay, &commit, f.at);
    assert!(!done.outputs.iter().any(|output| matches!(
        output,
        Output::Send {
            control: Control::Stopped(_),
            ..
        }
    )));
    let fresh = f.control(&mut relay, connection(1), "registerInitB64", f.at);
    assert!(
        !fresh
            .outputs
            .iter()
            .any(|output| matches!(output, Output::ChallengeNeeded(_)))
    );
}

#[test]
fn termination_at_grace_expiry_only_deletes_the_exact_detached_route() {
    let f = Fixture::new();
    let mut relay = f.relay();
    attributed(&f, &mut relay);
    let detach = work(&relay.handle(Input::Disconnected(connection(1)), f.at));
    let Record::Grace(route) = next_record(&detach) else {
        panic!("grace")
    };
    let _ = complete(&mut relay, &detach, f.at);
    assert_eq!(relay.access_at(f.at).attribution(), Some(OWNER));
    assert_eq!(
        relay.access_at(route.deadline()),
        crate::lifecycle::RouteAccess::Vacant
    );
    let step = relay.handle(
        Input::Terminate {
            credential: [5; 16],
            stop_id: StopId::new([7; 16]).unwrap(),
        },
        route.deadline(),
    );
    let deletion = work(&step);
    assert!(matches!(&deletion.operation, Storage::CompareExchange {
        expected: Some(record), next: None
    } if **record == route.record()));
    let done = complete(&mut relay, &deletion, route.deadline());
    assert!(done.outputs.is_empty());
    assert!(relay.stored.is_none());
}

#[test]
fn authorizing_closes_invalid_reentry_and_respects_reload_fence() {
    let f = Fixture::new();
    let mut relay = f.relay();
    let first = connection(1);
    assert_eq!(relay.handle(Input::Connected(first), f.at).refusal, None);
    let request = RegistrationRequest::from_frame(first, &f.frame("registerInitB64")).unwrap();
    assert_eq!(
        relay.handle(Input::Authorizing(&request), f.at).refusal,
        None
    );

    // A second REGISTER_INIT while policy I/O is pending fails closed directly in relay-core
    // and preserves the HandshakeClosed(UnexpectedFrame) trace.
    let duplicate = relay.handle(Input::Authorizing(&request), f.at);
    assert_eq!(duplicate.refusal, Some(Error::Unavailable));
    assert!(duplicate.outputs.iter().any(|output| matches!(
        output,
        Output::Close(target) if *target == first
    )));
    assert!(relay.observer().0.iter().any(|obs| matches!(
        obs,
        Observation::Relay {
            connection: Some(target),
            decision: RelayDecision::HandshakeClosed(crate::handshake::CloseReason::UnexpectedFrame),
            ..
        } if *target == first
    )));
    assert_eq!(relay.connection_usage().controls, 0);

    // Concurrent wire frames during authorization also close and retire the control socket.
    let second = connection(2);
    assert_eq!(relay.handle(Input::Connected(second), f.at).refusal, None);
    let second_request =
        RegistrationRequest::from_frame(second, &f.frame("registerInitB64")).unwrap();
    assert_eq!(
        relay
            .handle(Input::Authorizing(&second_request), f.at)
            .refusal,
        None
    );
    let intruded = f.control(&mut relay, second, "joinB64", f.at);
    assert!(intruded.outputs.iter().any(|output| matches!(
        output,
        Output::Close(target) if *target == second
    )));
    assert_eq!(relay.connection_usage().controls, 0);

    // ReloadRequired fences both Authorizing and Register without advancing state.
    let third = connection(3);
    assert_eq!(relay.handle(Input::Connected(third), f.at).refusal, None);
    let third_request =
        RegistrationRequest::from_frame(third, &f.frame("registerInitB64")).unwrap();
    relay.runtime = RuntimeStatus::ReloadRequired;
    assert_eq!(
        relay
            .handle(Input::Authorizing(&third_request), f.at)
            .refusal,
        Some(Error::Unavailable)
    );
    assert_eq!(
        relay
            .handle(
                Input::Register(third_request.resolve(RegistrationDecision::Granted(OWNER), f.at)),
                f.at
            )
            .refusal,
        Some(Error::Unavailable)
    );
}

#[test]
fn register_checks_connection_state_and_bound_init_before_emitting_errors() {
    let f = Fixture::new();
    let mut relay = f.relay();

    // 1) A stale refusal for an already-retired socket does not send an error frame.
    let retired = connection(10);
    assert_eq!(relay.handle(Input::Connected(retired), f.at).refusal, None);
    let stale_req = RegistrationRequest::from_frame(retired, &f.frame("registerInitB64")).unwrap();
    assert_eq!(
        relay.handle(Input::Authorizing(&stale_req), f.at).refusal,
        None
    );
    let _ = f.control(&mut relay, retired, "joinB64", f.at);
    assert_eq!(relay.connection_usage().controls, 0);
    let stale = relay.handle(
        Input::Register(stale_req.resolve(RegistrationDecision::SERVICE_UNAVAILABLE, f.at)),
        f.at,
    );
    assert_eq!(stale.refusal, Some(Error::UnknownConnection));
    assert!(stale.outputs.is_empty());
    assert!(!relay.observer().0.iter().any(|obs| matches!(
        obs,
        Observation::Relay {
            connection: Some(target),
            decision: RelayDecision::RegistrationRefused(_),
            ..
        } if *target == retired
    )));

    // 2) A mismatched RegisterInit after Authorizing fails closed without RegistrationAuthorized.
    let mismatched = connection(11);
    assert_eq!(
        relay.handle(Input::Connected(mismatched), f.at).refusal,
        None
    );
    let first_req =
        RegistrationRequest::from_frame(mismatched, &f.frame("registerInitB64")).unwrap();
    assert_eq!(
        relay.handle(Input::Authorizing(&first_req), f.at).refusal,
        None
    );
    let mut other_frame = f.frame("registerInitB64");
    other_frame[52] ^= 0xff;
    let other_req = RegistrationRequest::from_frame(mismatched, &other_frame).unwrap();
    let mismatch = relay.handle(
        Input::Register(other_req.resolve(RegistrationDecision::Granted(OWNER), f.at)),
        f.at,
    );
    assert_eq!(mismatch.refusal, Some(Error::Unavailable));
    assert!(mismatch.outputs.iter().any(|output| matches!(
        output,
        Output::Close(target) if *target == mismatched
    )));
    assert!(relay.observer().0.iter().any(|obs| matches!(
        obs,
        Observation::Relay {
            connection: Some(target),
            decision: RelayDecision::HandshakeClosed(crate::handshake::CloseReason::UnexpectedFrame),
            ..
        } if *target == mismatched
    )));
    assert!(!relay.observer().0.iter().any(|obs| matches!(
        obs,
        Observation::Relay {
            connection: Some(target),
            decision: RelayDecision::RegistrationAuthorized(_),
            ..
        } if *target == mismatched
    )));

    // 3) Non-first-frame sockets (e.g. established sender) receiving a refused Register
    //    disconnect without emitting AccessDenied as a policy oracle.
    let _ = attributed(&f, &mut relay);
    let established = connection(1);
    let bogus = RegistrationRequest::from_frame(established, &f.frame("registerInitB64")).unwrap();
    let refused = relay.handle(
        Input::Register(bogus.resolve(RegistrationDecision::Denied, f.at)),
        f.at,
    );
    assert_eq!(refused.refusal, Some(Error::Unavailable));
    assert!(
        !refused
            .outputs
            .iter()
            .any(|output| matches!(output, Output::Send { .. }))
    );
    assert!(refused.outputs.iter().any(|output| matches!(
        output,
        Output::Close(target) if *target == established
    )));

    // 4) Skipping Input::Authorizing on a fresh AwaitingFirstFrame socket fails
    //    closed without advancing admission or emitting policy error frames.
    for (id, decision) in [
        (12, RegistrationDecision::Granted(OWNER)),
        (13, RegistrationDecision::Denied),
    ] {
        let direct = connection(id);
        assert_eq!(relay.handle(Input::Connected(direct), f.at).refusal, None);
        let req = RegistrationRequest::from_frame(direct, &f.frame("registerInitB64")).unwrap();
        let step = relay.handle(Input::Register(req.resolve(decision, f.at)), f.at);
        assert_eq!(step.refusal, Some(Error::Unavailable));
        assert!(
            !step
                .outputs
                .iter()
                .any(|output| matches!(output, Output::Send { .. } | Output::ChallengeNeeded(_)))
        );
        assert!(step.outputs.iter().any(|output| matches!(
            output,
            Output::Close(target) if *target == direct
        )));
        assert!(relay.observer().0.iter().any(|obs| matches!(
            obs,
            Observation::Relay {
                connection: Some(target),
                decision: RelayDecision::HandshakeClosed(crate::handshake::CloseReason::UnexpectedFrame),
                ..
            } if *target == direct
        )));
    }
}

#[test]
fn repeated_disconnect_and_unknown_unsupported_do_not_emit_phantom_traces_or_frames() {
    let f = Fixture::new();
    let mut relay = f.relay();

    // Unknown or already-retired sockets never get UnsupportedMode error frames.
    let unknown = relay.handle(Input::Unsupported(connection(9)), f.at);
    assert_eq!(unknown.refusal, Some(Error::UnknownConnection));
    assert!(unknown.outputs.is_empty());

    // A control socket retired by kernel close does not emit phantom Disconnected traces
    // on subsequent Input::Disconnected calls.
    let control = connection(10);
    assert_eq!(relay.handle(Input::Connected(control), f.at).refusal, None);
    let unsupported = relay.handle(Input::Unsupported(control), f.at);
    assert!(unsupported.outputs.iter().any(|output| matches!(
        output,
        Output::Close(target) if *target == control
    )));
    let _ = relay.handle(Input::Disconnected(control), f.at);
    let _ = relay.handle(Input::Disconnected(control), f.at);
    let control_disconnects = relay
        .observer()
        .0
        .iter()
        .filter(|obs| {
            matches!(
                obs,
                Observation::Relay {
                    connection: Some(target),
                    decision: RelayDecision::Disconnected,
                    ..
                } if *target == control
            )
        })
        .count();
    assert_eq!(control_disconnects, 0);

    // An established socket emits Disconnected once across repeated Disconnected and Closed.
    let _ = attributed(&f, &mut relay);
    let owner = connection(1);
    let _ = relay.handle(Input::Disconnected(owner), f.at);
    let _ = relay.handle(Input::Disconnected(owner), f.at);
    let _ = relay.handle(Input::Closed(owner), f.at);
    let owner_disconnects = relay
        .observer()
        .0
        .iter()
        .filter(|obs| {
            matches!(
                obs,
                Observation::Relay {
                    connection: Some(target),
                    decision: RelayDecision::Disconnected,
                    ..
                } if *target == owner
            )
        })
        .count();
    assert_eq!(owner_disconnects, 1);
}
