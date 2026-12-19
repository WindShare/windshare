use super::*;

#[test]
fn attachment_budget_validates_worst_case_snapshot_bounds() {
    assert!(AttachmentBudget::new(100, 100).is_none());
    assert!(AttachmentBudget::new(100, 200).is_none());
    let tight = AttachmentBudget::new(64, 16).unwrap();
    assert_eq!(tight.payload_bytes(), 48);
    assert_eq!(tight.check(1), Err(Error::CheckpointCapacity));

    let sufficient = AttachmentBudget::new(16_384, 512).unwrap();
    assert_eq!(sufficient.check(32), Ok(()));
    assert_eq!(sufficient.check(usize::MAX), Err(Error::CheckpointCapacity));
}

#[test]
fn snapshot_connection_rejects_pending_work_stop_barrier_and_unestablished_sockets() {
    let fixture = Fixture::new();
    let mut relay = fixture.relay();
    let _ = relay.handle(Input::Connected(connection(2)), fixture.at);
    // Unestablished handshakes are not snapshotted.
    assert!(relay.snapshot_connection(connection(2)).unwrap().is_none());
    let pending = fixture.begin_registration(&mut relay);
    assert_eq!(
        relay.snapshot_connection(connection(1)).unwrap_err(),
        Error::CheckpointBusy
    );
    let _ = complete(&mut relay, &pending, fixture.at);
    assert!(relay.snapshot_connection(connection(1)).unwrap().is_some());

    // Pending STOP work refuses snapshotting.
    fixture.prepare_stop(&mut relay);
    let _intent = work(&fixture.stop(&mut relay));
    assert_eq!(
        relay.snapshot_connection(connection(1)).unwrap_err(),
        Error::CheckpointBusy
    );
}

#[test]
fn cold_wake_closes_unestablished_sockets_and_isolates_missing_receiver_snapshot() {
    let fixture = Fixture::new();
    let mut relay = fixture.relay();
    let stored = fixture.register(&mut relay);
    let (lost, _) = fixture.join(&mut relay, 2);
    let (healthy, _) = fixture.join(&mut relay, 3);
    for key in [lost, healthy] {
        let receipt = receive(&mut relay, key, fixture.at);
        assert_eq!(
            relay
                .submit(&receipt, fixture.at, |_| Submission::Complete)
                .refusal,
            None
        );
    }
    activate(&mut relay, healthy, fixture.at);
    // Connection 4 is an unestablished handshake; connection 2 loses its snapshot.
    assert_eq!(
        relay
            .handle(Input::Connected(connection(4)), fixture.at)
            .refusal,
        None
    );
    let kept: Vec<_> = [connection(1), connection(3)]
        .into_iter()
        .map(|conn| {
            let encoded = relay.snapshot_connection(conn).unwrap().unwrap().encode();
            ConnectionSnapshot::decode(&encoded, relay.limits).unwrap()
        })
        .collect();
    let (mut restored, step) = Relay::restore_hibernated(
        fixture.identity(2),
        relay.limits,
        &Hibernated {
            record: Some(stored),
            last_session: relay.last_session(),
            surviving: &[connection(1), connection(2), connection(3), connection(4)],
            connections: &kept,
        },
        Trace::default(),
        fixture.at,
    )
    .unwrap();
    // Both the lost receiver and unestablished handshake are closed.
    for dropped in [connection(2), connection(4)] {
        assert!(
            step.outputs
                .iter()
                .any(|output| matches!(output, Output::Close(target) if *target == dropped))
        );
    }
    assert!(!step.outputs.iter().any(|output| matches!(
        output,
        Output::Close(target) if *target == connection(1) || *target == connection(3)
    )));
    // The orphaned flow on the sender's ledger is retired for discard, preserving both
    // the orphaned and healthy submitted charges.
    assert!(
        step.outputs
            .iter()
            .any(|output| matches!(output, Output::Discard(flow) if flow.session() == lost))
    );
    assert_eq!(
        ledger_of(&restored, connection(1)).usage().submitted,
        Counts::new(2, 42)
    );
    // Healthy sibling session continues forwarding unaffected.
    let forwarded = receive_from(&mut restored, healthy, healthy.sender(), fixture.at);
    assert_eq!(
        restored
            .submit(&forwarded, fixture.at, |_| Submission::Complete)
            .refusal,
        None
    );
}

#[test]
fn cold_wake_preserves_last_session_watermark_and_rejects_foreign_or_duplicate_snapshots() {
    let fixture = Fixture::new();
    let mut relay = fixture.relay();
    let stored = fixture.register(&mut relay);
    let (first, _) = fixture.join(&mut relay, 2);
    assert_eq!(relay.last_session(), 1);
    let sender_snap = ConnectionSnapshot::decode(
        &relay
            .snapshot_connection(connection(1))
            .unwrap()
            .unwrap()
            .encode(),
        relay.limits,
    )
    .unwrap();
    // Duplicate surviving connection is rejected.
    assert_eq!(
        Relay::restore_hibernated(
            fixture.identity(2),
            relay.limits,
            &Hibernated {
                record: Some(stored),
                last_session: 5,
                surviving: &[connection(1), connection(1)],
                connections: core::slice::from_ref(&sender_snap),
            },
            Trace::default(),
            fixture.at,
        )
        .unwrap_err(),
        Error::InvalidCheckpoint
    );
    // Snapshot not listed in surviving is rejected.
    assert_eq!(
        Relay::restore_hibernated(
            fixture.identity(2),
            relay.limits,
            &Hibernated {
                record: Some(stored),
                last_session: 5,
                surviving: &[],
                connections: core::slice::from_ref(&sender_snap),
            },
            Trace::default(),
            fixture.at,
        )
        .unwrap_err(),
        Error::InvalidCheckpoint
    );
    // Valid wake with higher persisted watermark never reissues earlier session IDs.
    let (mut restored, _) = Relay::restore_hibernated(
        fixture.identity(2),
        relay.limits,
        &Hibernated {
            record: Some(stored),
            last_session: 5,
            surviving: &[connection(1)],
            connections: &[sender_snap],
        },
        Trace::default(),
        fixture.at,
    )
    .unwrap();
    assert_eq!(restored.last_session(), 5);
    let (next, _) = fixture.join(&mut restored, 3);
    assert_ne!(next.wire_id(), first.wire_id());
    assert_eq!(restored.last_session(), 6);
}

#[test]
fn connection_snapshot_persists_explicit_role_and_validates_role_bounds_without_owner() {
    // Role byte sits right after FORMAT (1) + identity (60) + ConnectionRef (16).
    const ROLE_OFFSET: usize = 1 + 32 + 12 + 16 + ConnectionRef::ENCODED_BYTES;

    let fixture = Fixture::new();
    let mut relay = fixture.relay();
    let stored = fixture.register(&mut relay);
    let _ = fixture.join(&mut relay, 2);
    let _ = fixture.join(&mut relay, 3);
    let sender_bytes = relay
        .snapshot_connection(connection(1))
        .unwrap()
        .unwrap()
        .encode();
    let first_receiver_bytes = relay
        .snapshot_connection(connection(2))
        .unwrap()
        .unwrap()
        .encode();
    let second_receiver_bytes = relay
        .snapshot_connection(connection(3))
        .unwrap()
        .unwrap()
        .encode();

    assert_eq!(sender_bytes[0], 2);
    assert_eq!(first_receiver_bytes[0], 2);
    // Reject legacy v1 snapshots (no explicit role byte) at the version byte
    // instead of decoding Liveness's leading 0x00 nonce byte as ROLE_SENDER.
    let mut legacy_v1 = Vec::with_capacity(sender_bytes.len() - 1);
    legacy_v1.push(1);
    legacy_v1.extend_from_slice(&sender_bytes[1..ROLE_OFFSET]);
    legacy_v1.extend_from_slice(&sender_bytes[ROLE_OFFSET + 1..]);
    assert_eq!(legacy_v1[ROLE_OFFSET], 0);
    assert_eq!(
        ConnectionSnapshot::decode(&legacy_v1, relay.limits).unwrap_err(),
        Error::InvalidCheckpoint
    );
    let mut wrong_version = sender_bytes.clone();
    wrong_version[0] = 1;
    assert_eq!(
        ConnectionSnapshot::decode(&wrong_version, relay.limits).unwrap_err(),
        Error::InvalidCheckpoint
    );

    let sender = ConnectionSnapshot::decode(&sender_bytes, relay.limits).unwrap();
    let first_receiver = ConnectionSnapshot::decode(&first_receiver_bytes, relay.limits).unwrap();
    let second_receiver = ConnectionSnapshot::decode(&second_receiver_bytes, relay.limits).unwrap();
    assert_eq!(sender.role(), crate::handshake::ConnectionRole::Sender);
    assert_eq!(
        first_receiver.role(),
        crate::handshake::ConnectionRole::Receiver
    );

    let mut invalid_role = sender_bytes.clone();
    invalid_role[ROLE_OFFSET] = 9;
    assert_eq!(
        ConnectionSnapshot::decode(&invalid_role, relay.limits).unwrap_err(),
        Error::InvalidCheckpoint
    );

    // A snapshot carrying receiver-owned sessions cannot claim the Sender role.
    let mut sender_with_sessions = first_receiver_bytes;
    sender_with_sessions[ROLE_OFFSET] = 0;
    assert_eq!(
        ConnectionSnapshot::decode(&sender_with_sessions, relay.limits).unwrap_err(),
        Error::InvalidCheckpoint
    );

    // The published owner connection cannot be restored with a Receiver snapshot.
    let mut owner_as_receiver = sender_bytes;
    owner_as_receiver[ROLE_OFFSET] = 1;
    let owner_as_receiver = ConnectionSnapshot::decode(&owner_as_receiver, relay.limits).unwrap();
    assert_eq!(
        Relay::restore_hibernated(
            fixture.identity(2),
            relay.limits,
            &Hibernated {
                record: Some(stored),
                last_session: relay.last_session(),
                surviving: &[connection(1)],
                connections: &[owner_as_receiver],
            },
            Trace::default(),
            fixture.at,
        )
        .unwrap_err(),
        Error::InvalidCheckpoint
    );

    // Even without a published owner (`record = None`), receiver snapshots still
    // cannot exceed `limits.receivers`.
    let tight = Limits {
        senders: 2,
        receivers: 1,
        ..relay.limits
    };
    assert_eq!(
        Relay::restore_hibernated(
            fixture.identity(2),
            tight,
            &Hibernated {
                record: None,
                last_session: relay.last_session(),
                surviving: &[connection(2), connection(3)],
                connections: &[first_receiver, second_receiver],
            },
            Trace::default(),
            fixture.at,
        )
        .unwrap_err(),
        Error::InvalidCheckpoint
    );
}
