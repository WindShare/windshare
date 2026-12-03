use super::*;
use crate::flow::{ReceiveCapacity, Refusal, Usage};

const MAX_FRAME: u64 = OpaqueHeader::MAX_ENCODED_BYTES as u64;

fn join_capacity(
    fixture: &Fixture,
    relay: &mut Relay,
    receiver: u64,
    capacity: Counts,
) -> RelayStep {
    let mut frame = fixture.frame("joinB64");
    let offset = frame.len() - ReceiveCapacity::ENCODED_BYTES;
    frame[offset..offset + 8].copy_from_slice(&capacity.frames.to_be_bytes());
    frame[offset + 8..].copy_from_slice(&capacity.encoded_bytes.to_be_bytes());
    assert_eq!(
        relay
            .handle(Input::Connected(connection(receiver)), fixture.at)
            .refusal,
        None
    );
    relay.handle(
        Input::Control {
            connection: connection(receiver),
            frame: &frame,
        },
        fixture.at,
    )
}

fn grants(step: &RelayStep) -> Vec<crate::flow::Grant> {
    step.outputs
        .iter()
        .filter_map(|output| match output {
            Output::Send {
                control: Control::Grant(grant),
                ..
            } => Some(*grant),
            _ => None,
        })
        .collect()
}

#[test]
fn insufficient_receiver_capacity_rolls_back_both_startup_directions() {
    let fixture = Fixture::new();
    let mut limits = Fixture::limits();
    let startup = Counts::new(2, 2 * MAX_FRAME);
    limits.delivery = crate::flow::Limits::new(
        limits.delivery.total(),
        limits.delivery.startup_reserve(),
        startup,
        Duration::from_millis(SETTLEMENT_BUDGET),
    )
    .unwrap();
    let (mut relay, _) = Relay::restore(
        fixture.identity(1),
        limits,
        None,
        Trace::default(),
        fixture.at,
    )
    .unwrap();
    fixture.register(&mut relay);
    for (receiver, capacity) in [
        (2, Counts::new(1, 2 * MAX_FRAME)),
        (3, Counts::new(2, 2 * MAX_FRAME - 1)),
    ] {
        let denied = join_capacity(&fixture, &mut relay, receiver, capacity);
        assert_eq!(grants(&denied), []);
        assert!(denied.outputs.iter().any(
            |output| matches!(output, Output::Close(value) if *value == connection(receiver))
        ));
        for destination in [connection(1), connection(receiver)] {
            assert_eq!(ledger_of(&relay, destination).usage(), Usage::default());
            assert_eq!(ledger_of(&relay, destination).flows().count(), 0);
        }
    }
    assert_eq!(
        grants(&join_capacity(&fixture, &mut relay, 4, startup)).len(),
        2
    );
}

#[test]
fn asymmetric_connection_capacity_and_host_policy_both_bound_grants() {
    let fixture = Fixture::new();
    let mut relay = fixture.relay();
    fixture.register(&mut relay);
    let step = join_capacity(&fixture, &mut relay, 2, Counts::new(2, 2 * MAX_FRAME));
    let initial = grants(&step);
    assert_eq!(initial.len(), 2);
    let [up, down] = [initial[0].flow, initial[1].flow];
    for (flow, credit) in [
        (down, Counts::new(1, MAX_FRAME)),
        (up, Counts::new(8, 8 * MAX_FRAME)),
    ] {
        assert_eq!(
            relay
                .handle(Input::Grant { flow, credit }, fixture.at)
                .refusal,
            None
        );
    }
    for flow in [up, down] {
        for credit in [Counts::new(1, 0), Counts::new(0, 1)] {
            let before = ledger_of(&relay, flow.destination()).usage();
            assert_eq!(
                relay
                    .handle(Input::Grant { flow, credit }, fixture.at)
                    .refusal,
                Some(Error::Flow(Refusal::DeliveryCapacity))
            );
            assert_eq!(ledger_of(&relay, flow.destination()).usage(), before);
        }
    }
    // Two one-frame receivers can share a sender; declarations do not resize the share.
    let another = join_capacity(&fixture, &mut relay, 3, Counts::new(1, MAX_FRAME));
    assert_eq!(grants(&another).len(), 2);
}

#[cfg(feature = "hibernation")]
#[test]
fn hibernation_retains_each_capacity_and_all_outstanding_budget() {
    let fixture = Fixture::new();
    let mut relay = fixture.relay();
    let stored = fixture.register(&mut relay);
    let step = join_capacity(&fixture, &mut relay, 2, Counts::new(1, MAX_FRAME));
    let grants = grants(&step);
    let [up, down] = [grants[0].flow, grants[1].flow];
    let receipt = receive(&mut relay, up.session(), fixture.at);
    assert_eq!(
        relay
            .submit(&receipt, fixture.at, |_| Submission::Complete)
            .refusal,
        None
    );
    activate(&mut relay, up.session(), fixture.at);
    let before = ledger_of(&relay, up.destination()).usage();
    let snapshots = snapshot_all(&relay);
    let (mut restored, step) = Relay::restore_hibernated(
        fixture.identity(2),
        Fixture::limits(),
        &Hibernated {
            record: Some(stored),
            last_session: relay.last_session(),
            surviving: &[connection(1), connection(2)],
            connections: &snapshots,
        },
        Trace::default(),
        fixture.at,
    )
    .unwrap();
    assert!(step.outputs.is_empty());
    assert_eq!(ledger_of(&restored, up.destination()).usage(), before);
    assert_eq!(before.submitted, Counts::new(1, 21));
    assert_eq!(
        ledger_of(&restored, down.destination())
            .receive_capacity()
            .unwrap()
            .counts(),
        Counts::new(1, MAX_FRAME)
    );
    assert_eq!(
        restored
            .handle(
                Input::Grant {
                    flow: down,
                    credit: Counts::new(1, 0)
                },
                fixture.at
            )
            .refusal,
        Some(Error::Flow(Refusal::DeliveryCapacity))
    );
    restored
        .generations
        .update_ledger(
            down.destination(),
            |ledger| {
                let original = ledger.receive_capacity().unwrap();
                let usage = ledger.usage();
                assert_eq!(ledger.declare_capacity(original, fixture.at), Ok(()));
                assert_eq!(
                    ledger.declare_capacity(
                        ReceiveCapacity::new(2, 2 * MAX_FRAME).unwrap(),
                        fixture.at
                    ),
                    Err(Refusal::CapacityChanged)
                );
                assert_eq!(ledger.usage(), usage);
            },
            &mut restored.observer,
        )
        .unwrap();
}

#[test]
fn stop_and_unclassified_connections_never_acquire_delivery_capacity() {
    let fixture = Fixture::new();
    let mut relay = fixture.relay();
    let _ = relay.handle(Input::Connected(connection(1)), fixture.at);
    assert!(relay.generations.ledger(&connection(1)).is_none());
    fixture.prepare_stop(&mut relay);
    assert!(relay.generations.ledger(&connection(99)).is_none());
}

#[test]
fn window_offers_follow_all_occupancy_stages_and_never_refill_from_replays() {
    let fixture = Fixture::new();
    let mut relay = fixture.relay();
    fixture.register(&mut relay);
    // A minimum-size destination must retain ordinary capacity after its
    // startup allowance; protecting the whole declaration would strand it.
    let joined = join_capacity(&fixture, &mut relay, 2, Counts::new(1, MAX_FRAME));
    let flow = grants(&joined)[1].flow;
    let target = Counts::new(4, 4 * MAX_FRAME);
    assert_eq!(relay.delivery_window(flow, target), Some(Counts::ZERO));
    let receipt = receive_from(
        &mut relay,
        flow.session(),
        flow.permit().source(),
        fixture.at,
    );
    assert_eq!(relay.delivery_window(flow, target), Some(Counts::ZERO));
    assert_eq!(
        relay
            .submit(&receipt, fixture.at, |_| Submission::Complete)
            .refusal,
        None
    );
    assert_eq!(relay.delivery_window(flow, target), Some(Counts::ZERO));
    let feedback = crate::flow::DeliveryConsumed::new(flow.session().wire_id(), Counts::new(1, 21))
        .unwrap()
        .encode();
    let consume = || Input::Control {
        connection: flow.destination(),
        frame: &feedback,
    };
    assert_eq!(relay.handle(consume(), fixture.at).refusal, None);
    let credit = relay.delivery_window(flow, target).unwrap();
    assert_eq!(credit, Counts::new(1, 21));
    assert_eq!(
        relay
            .handle(Input::Grant { flow, credit }, fixture.at)
            .refusal,
        None
    );
    assert_eq!(relay.handle(consume(), fixture.at).refusal, None);
    assert_eq!(relay.delivery_window(flow, target), Some(Counts::ZERO));
    let _ = relay.handle(
        Input::Cancel {
            participant: flow.destination(),
            session: flow.session().wire_id(),
        },
        fixture.at,
    );
    assert_eq!(relay.delivery_window(flow, target), None);
}

#[test]
fn grants_match_shared_wire_layout_and_check_increment_widths() {
    let fixture = Fixture::new();
    let mut relay = fixture.relay();
    fixture.register(&mut relay);
    let (_, flows) = fixture.join(&mut relay, 2);
    let flow = flows[0];
    let vector: serde_json::Value = session_case("fresh-relay-registration-proof");
    let mut expected = bytes(vector["sessionCreditB64"].as_str().unwrap());
    // The engine allocates IDs, so only the vector's identity is replaced.
    expected[8..16].copy_from_slice(flow.session().wire_id().as_bytes());
    let grant = crate::flow::Grant {
        flow,
        credit: Counts::new(2, 100),
    };
    assert_eq!(grant.encode().unwrap().as_slice(), expected);
    for credit in [
        Counts::ZERO,
        Counts::new(u64::from(u32::MAX) + 1, 1),
        Counts::new(1, u64::MAX),
    ] {
        assert!(crate::flow::Grant { flow, credit }.encode().is_err());
    }
}

#[test]
fn delivery_regular_capacity_reflects_lifecycle_clamping_and_small_declarations() {
    let fixture = Fixture::new();
    let mut relay = fixture.relay();
    assert_eq!(relay.delivery_regular_capacity(connection(99)), None);
    let _ = relay.handle(Input::Connected(connection(1)), fixture.at);
    assert_eq!(relay.delivery_regular_capacity(connection(1)), None);
    fixture.prepare_stop(&mut relay);
    assert_eq!(relay.delivery_regular_capacity(connection(99)), None);

    // `Fixture::limits()` has total = 16, startup_reserve = 8, startup_grant = 1.
    let mut relay = fixture.relay();
    fixture.register(&mut relay);
    assert_eq!(
        relay.delivery_regular_capacity(connection(1)),
        Some(Counts::new(8, 8 * MAX_FRAME))
    );
    let cases = [
        (2, Counts::new(256, 16 << 20), Counts::new(8, 8 * MAX_FRAME)),
        (
            3,
            Counts::new(10, 10 * MAX_FRAME),
            Counts::new(2, 2 * MAX_FRAME),
        ),
        (4, Counts::new(5, 5 * MAX_FRAME), Counts::new(1, MAX_FRAME)),
        (5, Counts::new(1, MAX_FRAME), Counts::new(1, MAX_FRAME)),
    ];
    for (receiver, declared, expected) in cases {
        let step = join_capacity(&fixture, &mut relay, receiver, declared);
        assert_eq!(grants(&step).len(), 2, "receiver {receiver}");
        assert_eq!(
            relay.delivery_regular_capacity(connection(receiver)),
            Some(expected),
            "receiver {receiver}"
        );
    }
}

#[cfg(feature = "hibernation")]
#[test]
fn hibernation_preserves_delivery_regular_capacity() {
    let fixture = Fixture::new();
    let mut relay = fixture.relay();
    let stored = fixture.register(&mut relay);
    let cases = [
        (2, Counts::new(256, 16 << 20), Counts::new(8, 8 * MAX_FRAME)),
        (
            3,
            Counts::new(10, 10 * MAX_FRAME),
            Counts::new(2, 2 * MAX_FRAME),
        ),
        (4, Counts::new(1, MAX_FRAME), Counts::new(1, MAX_FRAME)),
    ];
    for (receiver, declared, _) in cases {
        assert_eq!(
            grants(&join_capacity(&fixture, &mut relay, receiver, declared)).len(),
            2
        );
    }
    let snapshots = snapshot_all(&relay);
    let (restored, step) = Relay::restore_hibernated(
        fixture.identity(2),
        Fixture::limits(),
        &Hibernated {
            record: Some(stored),
            last_session: relay.last_session(),
            surviving: &[connection(1), connection(2), connection(3), connection(4)],
            connections: &snapshots,
        },
        Trace::default(),
        fixture.at,
    )
    .unwrap();
    assert!(step.outputs.is_empty());
    assert_eq!(
        restored.delivery_regular_capacity(connection(1)),
        Some(Counts::new(8, 8 * MAX_FRAME))
    );
    for (receiver, _, expected) in cases {
        assert_eq!(
            restored.delivery_regular_capacity(connection(receiver)),
            Some(expected),
            "receiver {receiver}"
        );
    }
    assert_eq!(restored.delivery_regular_capacity(connection(99)), None);
}
