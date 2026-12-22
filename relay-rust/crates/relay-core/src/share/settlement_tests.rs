use super::*;
use crate::flow::{DeliveryConsumed, Refusal, SettlementAck, SettlementNotice};

const ONE_FRAME: Counts = Counts::new(1, 21);
const TWO_FRAMES: Counts = Counts::new(2, 42);

fn wire(relay: &mut Relay, connection: ConnectionRef, frame: &[u8], at: UnixMillis) -> RelayStep {
    relay.handle(Input::Control { connection, frame }, at)
}

fn submit_one(relay: &mut Relay, key: SessionKey, at: UnixMillis) -> FlowKey {
    let receipt = receive(relay, key, at);
    assert_eq!(
        relay.submit(&receipt, at, |_| Submission::Complete).refusal,
        None
    );
    receipt.flow()
}

fn cancel(relay: &mut Relay, key: SessionKey, at: UnixMillis) {
    assert_eq!(
        relay
            .handle(
                Input::Cancel {
                    participant: key.receiver(),
                    session: key.wire_id()
                },
                at
            )
            .refusal,
        None
    );
}

fn discard(relay: &mut Relay, flows: &[FlowKey; 2], at: UnixMillis) -> Vec<SettlementNotice> {
    let mut notices = Vec::new();
    for flow in flows {
        let step = relay.handle(Input::Discarded(*flow), at);
        assert_eq!(step.refusal, None);
        for output in step.outputs {
            if let Output::Send {
                connection,
                control: Control::Settlement(notice),
            } = output
            {
                assert_eq!(connection, flow.destination());
                notices.push(SettlementNotice::decode(&notice.encode()).unwrap());
            }
        }
    }
    notices
}

#[test]
fn feedback_wakes_only_its_destination_after_a_real_release() {
    let fixture = Fixture::new();
    let mut rejected_relay = fixture.relay();
    fixture.register(&mut rejected_relay);
    let (rejected_key, _) = fixture.join(&mut rejected_relay, 2);
    let _ = fixture.join(&mut rejected_relay, 3);
    submit_one(&mut rejected_relay, rejected_key, fixture.at);

    let invalid = DeliveryConsumed::new(rejected_key.wire_id(), TWO_FRAMES)
        .unwrap()
        .encode();
    let refused = wire(
        &mut rejected_relay,
        rejected_key.sender(),
        &invalid,
        fixture.at,
    );
    assert_eq!(
        refused.refusal,
        Some(Error::Flow(Refusal::InvalidConsumption))
    );
    assert!(
        !refused
            .outputs
            .iter()
            .any(|output| matches!(output, Output::DeliveryReady(_)))
    );
    assert!(
        refused.outputs.iter().any(
            |output| matches!(output, Output::Close(target) if *target == rejected_key.sender())
        )
    );

    let mut relay = fixture.relay();
    fixture.register(&mut relay);
    let (key, _) = fixture.join(&mut relay, 2);
    let _ = fixture.join(&mut relay, 3);
    submit_one(&mut relay, key, fixture.at);

    let consumed = DeliveryConsumed::new(key.wire_id(), ONE_FRAME)
        .unwrap()
        .encode();
    let accepted = wire(&mut relay, key.sender(), &consumed, fixture.at);
    assert_eq!(accepted.refusal, None);
    assert!(matches!(
        accepted.outputs.as_slice(),
        [Output::DeliveryReady(destination)] if *destination == key.sender()
    ));
    let duplicate = wire(&mut relay, key.sender(), &consumed, fixture.at);
    assert_eq!(duplicate.refusal, None);
    assert!(duplicate.outputs.is_empty());
}

fn setup_two_submitted_frames(fixture: &Fixture) -> (Relay, SessionKey, [FlowKey; 2], FlowKey) {
    let mut relay = fixture.relay();
    fixture.register(&mut relay);
    let (key, flows) = fixture.join(&mut relay, 2);
    let flow = submit_one(&mut relay, key, fixture.at);
    assert_eq!(
        relay
            .handle(
                Input::Grant {
                    flow,
                    credit: ONE_FRAME
                },
                fixture.at
            )
            .refusal,
        None
    );
    submit_one(&mut relay, key, fixture.at);
    (relay, key, flows, flow)
}

fn setup_discarded_two_frames(
    fixture: &Fixture,
) -> (Relay, SessionKey, FlowKey, Vec<SettlementNotice>) {
    let (mut relay, key, flows, flow) = setup_two_submitted_frames(fixture);
    let consumed = DeliveryConsumed::new(key.wire_id(), ONE_FRAME)
        .unwrap()
        .encode();
    assert_eq!(
        wire(&mut relay, key.sender(), &consumed, fixture.at).refusal,
        None
    );
    cancel(&mut relay, key, fixture.at);
    let notices = discard(&mut relay, &flows, fixture.at);
    (relay, key, flow, notices)
}

fn assert_closes(step: &RelayStep, connection: ConnectionRef) {
    assert!(
        step.outputs
            .iter()
            .any(|output| matches!(output, Output::Close(target) if *target == connection))
    );
}

#[test]
fn wire_ack_requires_retirement_discard_and_exact_frozen_totals() {
    let fixture = Fixture::new();

    // Early wire ack before retirement is refused and closes the offending peer.
    let (mut early_relay, early_key, _, _) = setup_two_submitted_frames(&fixture);
    let early_ack = SettlementAck::new(early_key.wire_id(), TWO_FRAMES)
        .unwrap()
        .encode();
    let early = wire(&mut early_relay, early_key.sender(), &early_ack, fixture.at);
    assert_eq!(early.refusal, Some(Error::Flow(Refusal::NotRetired)));
    assert_closes(&early, early_key.sender());

    // Wire ack after cancel but before queue discard is refused and closes the peer.
    let (mut pending_relay, pending_key, _, _) = setup_two_submitted_frames(&fixture);
    let pending_consumed = DeliveryConsumed::new(pending_key.wire_id(), ONE_FRAME)
        .unwrap()
        .encode();
    assert_eq!(
        wire(
            &mut pending_relay,
            pending_key.sender(),
            &pending_consumed,
            fixture.at
        )
        .refusal,
        None
    );
    cancel(&mut pending_relay, pending_key, fixture.at);
    let pending_ack = SettlementAck::new(pending_key.wire_id(), TWO_FRAMES)
        .unwrap()
        .encode();
    let pending = wire(
        &mut pending_relay,
        pending_key.sender(),
        &pending_ack,
        fixture.at,
    );
    assert_eq!(pending.refusal, Some(Error::Flow(Refusal::CleanupPending)));
    assert_closes(&pending, pending_key.sender());

    let (mut relay, key, flow, notices) = setup_discarded_two_frames(&fixture);
    assert_eq!(notices.len(), 2);
    assert!(
        notices
            .iter()
            .all(|notice| notice.session() == key.wire_id())
    );
    assert!(notices.iter().any(|notice| notice.total() == TWO_FRAMES));
    assert!(notices.iter().any(|notice| notice.total() == Counts::ZERO));
    let before = ledger_of(&relay, key.sender()).snapshot(flow).unwrap();
    assert_eq!(before.usage.submitted, ONE_FRAME);
    for total in [
        Counts::ZERO,
        ONE_FRAME,
        Counts::new(2, 43),
        Counts::new(3, 63),
    ] {
        let (mut bad_relay, bad_key, bad_flow, _) = setup_discarded_two_frames(&fixture);
        let wrong = SettlementAck::new(bad_key.wire_id(), total)
            .unwrap()
            .encode();
        let refused = wire(&mut bad_relay, bad_key.sender(), &wrong, fixture.at);
        assert_eq!(
            refused.refusal,
            Some(Error::Flow(Refusal::InvalidSettlement))
        );
        assert_closes(&refused, bad_key.sender());
        assert_eq!(
            ledger_of(&bad_relay, bad_key.sender()).snapshot(bad_flow),
            Some(before)
        );
    }

    let (mut trunc_relay, trunc_key, _, _) = setup_discarded_two_frames(&fixture);
    let trunc_ack = SettlementAck::new(trunc_key.wire_id(), TWO_FRAMES)
        .unwrap()
        .encode();
    let truncated = wire(
        &mut trunc_relay,
        trunc_key.sender(),
        &trunc_ack[..trunc_ack.len() - 1],
        fixture.at,
    );
    assert!(matches!(truncated.refusal, Some(Error::Frame(_))));
    assert_closes(&truncated, trunc_key.sender());

    let ack = SettlementAck::new(key.wire_id(), TWO_FRAMES)
        .unwrap()
        .encode();
    let wrong_generation = ConnectionRef {
        generation: NonZeroU64::new(2).unwrap(),
        ..key.sender()
    };
    let unknown = wire(&mut relay, wrong_generation, &ack, fixture.at);
    assert_eq!(unknown.refusal, Some(Error::UnknownConnection));
    assert!(unknown.outputs.is_empty());
    assert_eq!(ledger_of(&relay, key.sender()).snapshot(flow), Some(before));

    assert_eq!(
        relay.generations.connection(&key.sender()).unwrap().phase(),
        ConnectionPhase::Established
    );
    let settled = wire(&mut relay, key.sender(), &ack, fixture.at);
    assert_eq!(settled.refusal, None);
    assert!(
        settled.outputs.iter().any(
            |output| matches!(output, Output::DeliveryReady(target) if *target == key.sender())
        )
    );
    assert!(
        !settled
            .outputs
            .iter()
            .any(|output| matches!(output, Output::Close(target) if *target == key.sender()))
    );
    assert_eq!(
        relay.generations.connection(&key.sender()).unwrap().phase(),
        ConnectionPhase::Established
    );
    assert!(ledger_of(&relay, key.sender()).snapshot(flow).is_none());
}

#[test]
fn consumed_cannot_prove_queue_discard_and_replayed_ack_cannot_touch_reused_slots() {
    let fixture = Fixture::new();
    let mut relay = fixture.relay();
    fixture.register(&mut relay);
    let (key, flows) = fixture.join(&mut relay, 2);
    let flow = submit_one(&mut relay, key, fixture.at);
    assert_eq!(
        relay
            .handle(
                Input::Grant {
                    flow,
                    credit: TWO_FRAMES
                },
                fixture.at
            )
            .refusal,
        None
    );
    submit_one(&mut relay, key, fixture.at);
    let queued = receive(&mut relay, key, fixture.at);
    cancel(&mut relay, key, fixture.at);
    let consumed = DeliveryConsumed::new(key.wire_id(), ONE_FRAME)
        .unwrap()
        .encode();
    assert_eq!(
        wire(&mut relay, key.sender(), &consumed, fixture.at).refusal,
        None
    );
    let retained = ledger_of(&relay, key.sender()).snapshot(flow).unwrap();
    assert_eq!(retained.usage.received, ONE_FRAME);
    assert_eq!(retained.usage.submitted, ONE_FRAME);
    drop(queued);
    let notices = discard(&mut relay, &flows, fixture.at);
    assert!(notices.iter().any(|notice| notice.total() == TWO_FRAMES));
    let ack = SettlementAck::new(key.wire_id(), TWO_FRAMES)
        .unwrap()
        .encode();
    assert_eq!(
        wire(&mut relay, key.sender(), &ack, fixture.at).refusal,
        None
    );
    assert!(ledger_of(&relay, key.sender()).snapshot(flow).is_none());
    for _ in 0..2 {
        let duplicate = wire(&mut relay, key.sender(), &ack, fixture.at);
        assert_eq!(duplicate.refusal, None);
        assert!(duplicate.outputs.is_empty());
    }
    let (next, _) = fixture.join(&mut relay, 3);
    let next_flow = submit_one(&mut relay, next, fixture.at);
    let before = ledger_of(&relay, next.sender()).snapshot(next_flow);
    let stale = wire(&mut relay, key.sender(), &ack, fixture.at);
    assert_eq!(stale.refusal, None);
    assert!(stale.outputs.is_empty());
    assert_eq!(ledger_of(&relay, next.sender()).snapshot(next_flow), before);
    assert_ne!(next.wire_id(), key.wire_id());
}

#[cfg(feature = "hibernation")]
#[test]
fn hibernated_wire_ack_after_deadline_cannot_reopen_a_closing_connection() {
    let fixture = Fixture::new();
    let mut relay = fixture.relay();
    let stored = fixture.register(&mut relay);
    let (key, flows) = fixture.join(&mut relay, 2);
    submit_one(&mut relay, key, fixture.at);
    cancel(&mut relay, key, fixture.at);
    discard(&mut relay, &flows, fixture.at);
    let deadline = relay.deadline().unwrap();
    let snapshots = snapshot_all(&relay);
    let (mut restored, _) = Relay::restore_hibernated(
        fixture.identity(2),
        Fixture::limits(),
        &Hibernated {
            record: Some(stored),
            last_session: relay.last_session(),
            surviving: &[key.sender(), key.receiver()],
            connections: &snapshots,
        },
        Trace::default(),
        fixture.at,
    )
    .unwrap();
    assert_eq!(restored.deadline(), Some(deadline));
    let ack = SettlementAck::new(key.wire_id(), ONE_FRAME)
        .unwrap()
        .encode();
    let late = wire(&mut restored, key.sender(), &ack, deadline);
    assert_eq!(late.refusal, None);
    assert!(
        late.outputs
            .iter()
            .any(|output| matches!(output, Output::Close(target) if *target == key.sender()))
    );
    assert!(ledger_of(&restored, key.sender()).close_request().is_some());
    assert!(matches!(
        restored
            .generations
            .connection(&key.sender())
            .unwrap()
            .phase(),
        ConnectionPhase::Closing
    ));
    let _ = restored.handle(Input::Closed(key.sender()), deadline);
    assert_eq!(
        wire(&mut restored, key.sender(), &ack, deadline).refusal,
        Some(Error::UnknownConnection)
    );
}

#[test]
fn owner_control_obligation_tracks_unsettled_sender_flows_for_new_joiners() {
    let fixture = Fixture::new();
    let mut relay = fixture.relay();
    assert_eq!(relay.owner_control_obligation(connection(9)), None);
    let _ = fixture.register(&mut relay);
    assert_eq!(relay.owner_control_obligation(connection(9)), None);
    assert_eq!(
        relay
            .handle(Input::Connected(connection(9)), fixture.at)
            .refusal,
        None
    );
    assert_eq!(
        relay.owner_control_obligation(connection(9)),
        Some((connection(1), 0))
    );
    assert_eq!(relay.owner_control_obligation(connection(1)), None);

    let (key, flows) = fixture.join(&mut relay, 2);
    assert_eq!(relay.owner_control_obligation(key.receiver()), None);
    assert_eq!(
        relay.owner_control_obligation(connection(9)),
        Some((key.sender(), 1))
    );
    submit_one(&mut relay, key, fixture.at);
    cancel(&mut relay, key, fixture.at);
    // Still Discarding on the sender until Input::Discarded emits WS2N.
    assert_eq!(
        relay.owner_control_obligation(connection(9)),
        Some((key.sender(), 1))
    );
    let notices = discard(&mut relay, &flows, fixture.at);
    assert_eq!(notices.len(), 2);
    // Now Settling on the sender: its mandatory WS2N has already been emitted.
    assert_eq!(
        relay.owner_control_obligation(connection(9)),
        Some((key.sender(), 0))
    );
}

#[test]
fn immediate_close_skips_settlement_for_closing_peer_while_settling_healthy_sibling() {
    let fixture = Fixture::new();
    let mut relay = fixture.relay();
    fixture.register(&mut relay);
    let (key, flows) = fixture.join(&mut relay, 2);
    submit_one(&mut relay, key, fixture.at);

    // Receiver control violation closes the receiver immediately before its
    // flows are discarded (native hosts drop the port on Output::Close while
    // keeping the kernel entry in Closing until Event::Disconnected).
    let refused = wire(&mut relay, key.receiver(), b"WS2B", fixture.at);
    assert!(refused.refusal.is_some());
    let close_index = refused
        .outputs
        .iter()
        .position(|output| matches!(output, Output::Close(target) if *target == key.receiver()))
        .expect("offending receiver must close");
    let first_discard = refused
        .outputs
        .iter()
        .position(|output| matches!(output, Output::Discard(_)))
        .expect("receiver session flows must discard");
    assert!(close_index < first_discard);

    let mut settled_targets = Vec::new();
    for flow in flows {
        let step = relay.handle(Input::Discarded(flow), fixture.at);
        assert_eq!(step.refusal, None);
        for output in step.outputs {
            if let Output::Send {
                connection,
                control: Control::Settlement(_),
            } = output
            {
                settled_targets.push(connection);
            }
        }
    }
    assert_eq!(settled_targets, [key.sender()]);
}
