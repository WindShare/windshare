use super::*;

fn header(session: RelaySessionId) -> OpaqueHeader {
    let mut writer = Writer::<21>::with_header(*b"WS2O", 0);
    writer
        .put(session.as_bytes())
        .put(&1_u32.to_be_bytes())
        .put(&[1]);
    OpaqueHeader::decode(&writer.into_frame()).unwrap()
}

fn admission(session: RelaySessionId) -> Vec<u8> {
    let mut writer = Writer::<16>::with_header(*b"WS2M", 0);
    writer.put(session.as_bytes());
    writer.into_frame().to_vec()
}

fn sender_liveness(relay: &Relay, sender: ConnectionRef) -> (UnixMillis, UnixMillis) {
    let Some(liveness) = relay.generations.connection(&sender).unwrap().liveness() else {
        panic!("the shared sender must remain established");
    };
    (liveness.last_inbound(), liveness.deadline())
}

fn late_inputs(relay: &mut Relay, key: SessionKey, at: UnixMillis) {
    let usage = relay.delivery_usage(key.sender());
    let liveness = sender_liveness(relay, key.sender());
    let admitted = admission(key.wire_id());
    for input in [
        Input::Frame {
            source: key.sender(),
            header: header(key.wire_id()),
        },
        Input::Control {
            connection: key.sender(),
            frame: &admitted,
        },
        Input::Cancel {
            participant: key.sender(),
            session: key.wire_id(),
        },
    ] {
        let step = relay.handle(input, at);
        assert_eq!(step.refusal, None);
        assert!(step.outputs.is_empty(), "{step:?}");
        assert_eq!(relay.delivery_usage(key.sender()), usage);
        assert_eq!(
            sender_liveness(relay, key.sender()),
            liveness,
            "discarded traffic must not refresh liveness"
        );
    }
}

#[test]
fn receiver_loss_discards_late_ingress_before_and_after_session_collection() {
    let fixture = Fixture::new();
    let mut relay = fixture.relay();
    fixture.register(&mut relay);
    let (retired, flows) = fixture.join(&mut relay, 2);
    let (healthy, _) = fixture.join(&mut relay, 3);
    let pending = receive(&mut relay, retired, fixture.at);
    let _ = relay.handle(Input::Disconnected(retired.receiver()), fixture.at);
    assert!(relay.sessions.entries().contains_key(&retired.wire_id()));
    let later = UnixMillis(fixture.at.0 + 1);
    late_inputs(&mut relay, retired, later);
    assert!(
        relay
            .submit(&pending, later, |_| panic!("revoked handoff"))
            .refusal
            .is_some()
    );
    for flow in flows {
        let step = relay.handle(Input::Discarded(flow), later);
        assert_eq!(step.refusal, None);
    }
    let _ = relay.handle(Input::Closed(retired.receiver()), later);
    assert!(!relay.sessions.entries().contains_key(&retired.wire_id()));
    late_inputs(&mut relay, retired, UnixMillis(later.0 + 1));
    assert!(relay.observer().0.iter().any(|observation| matches!(
        observation,
        Observation::Relay {
            connection: Some(source),
            decision: RelayDecision::CollectedSessionInput {
                session, kind: crate::observation::SessionInputKind::Frame,
            }, ..
        } if *source == retired.sender() && *session == retired.wire_id()
    )));
    for source in [healthy.sender(), healthy.receiver()] {
        let received = receive_from(&mut relay, healthy, source, later);
        let step = relay.submit(&received, later, |_| Submission::Complete);
        assert_eq!(step.refusal, None);
    }
}

#[test]
fn expired_admission_discards_late_sender_confirmation_and_preserves_healthy_session() {
    let fixture = Fixture::new();
    let mut relay = fixture.relay();
    fixture.register(&mut relay);
    let (expired, _) = fixture.join(&mut relay, 2);
    let (healthy, _) = fixture.join(&mut relay, 3);
    let _ = receive(&mut relay, healthy, fixture.at);
    activate(&mut relay, healthy, fixture.at);
    let expiry = relay.sessions.entries()[&expired.wire_id()]
        .session
        .deadline()
        .unwrap();
    let step = relay.handle(
        Input::Frame {
            source: expired.sender(),
            header: header(expired.wire_id()),
        },
        expiry,
    );
    assert_eq!(step.refusal, None);
    assert!(
        step.outputs
            .iter()
            .any(|output| matches!(output, Output::Discard(_)))
    );
    assert!(
        !step
            .outputs
            .iter()
            .any(|output| matches!(output, Output::Received(_) | Output::Close(_)))
    );
    late_inputs(&mut relay, expired, expiry);
    let _ = receive_from(&mut relay, healthy, healthy.sender(), expiry);
}

#[test]
fn foreign_participants_and_unissued_session_ids_remain_refused() {
    let fixture = Fixture::new();
    let mut relay = fixture.relay();
    fixture.register(&mut relay);
    let (key, _) = fixture.join(&mut relay, 2);
    let admitted = admission(key.wire_id());
    for (index, retired) in [false, true].into_iter().enumerate() {
        if retired {
            let _ = relay.handle(Input::Disconnected(key.receiver()), fixture.at);
        }
        let foreign = connection(3 + index as u64);
        let _ = relay.handle(Input::Connected(foreign), fixture.at);
        for input in [
            Input::Admitted {
                sender: foreign,
                frame: SessionAdmitted::decode(&admitted).unwrap(),
            },
            Input::Cancel {
                participant: foreign,
                session: key.wire_id(),
            },
        ] {
            let step = relay.handle(input, fixture.at);
            assert_eq!(
                step.refusal,
                Some(Error::Session(crate::sessions::Refusal::WrongParticipant))
            );
            assert!(step.outputs.is_empty());
        }
        let frame_step = relay.handle(
            Input::Frame {
                source: foreign,
                header: header(key.wire_id()),
            },
            fixture.at,
        );
        assert_eq!(
            frame_step.refusal,
            Some(Error::Session(crate::sessions::Refusal::WrongParticipant))
        );
        assert!(matches!(
            frame_step.outputs.as_slice(),
            [Output::Close(target)] if *target == foreign
        ));
    }

    let unissued = RelaySessionId::new(u64::MAX.to_be_bytes()).unwrap();
    let admitted = admission(unissued);
    let cancel_step = relay.handle(
        Input::Cancel {
            participant: key.sender(),
            session: unissued,
        },
        fixture.at,
    );
    assert_eq!(cancel_step.refusal, Some(Error::UnknownSession));
    assert!(cancel_step.outputs.is_empty());

    for wire_frame in [true, false] {
        let mut isolated = fixture.relay();
        fixture.register(&mut isolated);
        let (session_key, _) = fixture.join(&mut isolated, 2);
        let input = if wire_frame {
            Input::Frame {
                source: session_key.sender(),
                header: header(unissued),
            }
        } else {
            Input::Control {
                connection: session_key.sender(),
                frame: &admitted,
            }
        };
        let step = isolated.handle(input, fixture.at);
        assert_eq!(step.refusal, Some(Error::UnknownSession));
        assert!(step.outputs.iter().any(
            |output| matches!(output, Output::Close(target) if *target == session_key.sender())
        ));
        assert!(
            !step
                .outputs
                .iter()
                .any(|output| matches!(output, Output::Received(_) | Output::Send { .. }))
        );
    }
}

fn rejected_traces(relay: &Relay) -> Vec<(Option<ConnectionRef>, Error)> {
    relay
        .observer()
        .0
        .iter()
        .filter_map(|observation| match observation {
            Observation::Relay {
                connection,
                decision: RelayDecision::Rejected(error),
                ..
            } => Some((*connection, *error)),
            _ => None,
        })
        .collect()
}

#[test]
fn peer_frame_and_input_refusals_emit_single_attributed_rejected_trace() {
    let fixture = Fixture::new();

    // Established control violation emits one Rejected trace attributed to its connection.
    let mut control_relay = fixture.relay();
    fixture.register(&mut control_relay);
    let (control_key, _) = fixture.join(&mut control_relay, 2);
    let control_step = control_relay.handle(
        Input::Control {
            connection: control_key.receiver(),
            frame: b"WS2B",
        },
        fixture.at,
    );
    let control_error = control_step
        .refusal
        .expect("truncated control frame must refuse");
    assert_eq!(
        rejected_traces(&control_relay),
        [(Some(control_key.receiver()), control_error)]
    );

    // Opaque frame violation emits one Rejected trace attributed to its source.
    let unissued = RelaySessionId::new(u64::MAX.to_be_bytes()).unwrap();
    let mut frame_relay = fixture.relay();
    fixture.register(&mut frame_relay);
    let (frame_key, _) = fixture.join(&mut frame_relay, 2);
    let frame_step = frame_relay.handle(
        Input::Frame {
            source: frame_key.sender(),
            header: header(unissued),
        },
        fixture.at,
    );
    assert_eq!(frame_step.refusal, Some(Error::UnknownSession));
    assert_eq!(
        rejected_traces(&frame_relay),
        [(Some(frame_key.sender()), Error::UnknownSession)]
    );

    // Other refused inputs (connection-scoped and flow-scoped) attribute to their connection.
    let mut input_relay = fixture.relay();
    fixture.register(&mut input_relay);
    let (key, flows) = fixture.join(&mut input_relay, 2);
    let unsupported_peer = connection(9);
    let _ = input_relay.handle(Input::Connected(unsupported_peer), fixture.at);
    let unsupported = input_relay.handle(Input::Unsupported(unsupported_peer), fixture.at);
    let unsupported_error = unsupported.refusal.expect("unsupported frame must refuse");
    assert_eq!(
        rejected_traces(&input_relay),
        [(Some(unsupported_peer), unsupported_error)]
    );

    let _ = input_relay.handle(Input::Disconnected(key.receiver()), fixture.at);
    let refused_grant = input_relay.handle(
        Input::Grant {
            flow: flows[0],
            credit: Counts::new(1, 21),
        },
        fixture.at,
    );
    let grant_error = refused_grant
        .refusal
        .expect("retired flow grant must refuse");
    assert_eq!(
        rejected_traces(&input_relay),
        [
            (Some(unsupported_peer), unsupported_error),
            (Some(flows[0].destination()), grant_error),
        ]
    );
}
