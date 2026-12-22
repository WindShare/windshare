extern crate std;
use super::*;
use crate::{
    clock::UnixMillis,
    flow::{Counts, FlowKey, ReceivedFrame},
    lifecycle::Incarnation,
    observation::{Observation, Observer},
    registration::RegisterInit,
    sessions::{OpaqueHeader, SessionAdmitted, SessionKey},
    test_vectors::{bytes, challenge_seed, relay_identity, session_case, unix_seconds},
    wire::Writer,
};
use core::{num::NonZeroU64, time::Duration};
use std::vec::Vec;

const SESSION_LIMIT: usize = 8;
const REGISTRATION_BUDGET: u64 = 5_000;
const STOP_BUDGET: u64 = 10_000;
const SETTLEMENT_BUDGET: u64 = 5_000;

#[derive(Default, Debug)]
struct Trace(Vec<Observation>);
impl Observer for Trace {
    fn observe(&mut self, observation: Observation) {
        self.0.push(observation);
    }
}
type Relay = ShareRelay<Trace>;

struct Fixture {
    data: serde_json::Value,
    at: UnixMillis,
}
impl Fixture {
    fn new() -> Self {
        let data: serde_json::Value = session_case("relay-capacity-registration");
        let at = UnixMillis(
            unix_seconds(data["expiresAt"].as_str().unwrap()).start().0 - REGISTRATION_BUDGET - 1,
        );
        Self { data, at }
    }
    fn text(&self, name: &str) -> &str {
        self.data[name].as_str().unwrap()
    }
    fn frame(&self, name: &str) -> Vec<u8> {
        bytes(self.text(name))
    }
    fn identity(&self, incarnation: u8) -> Identity {
        let init = RegisterInit::decode(&self.frame("registerInitB64")).unwrap();
        Identity {
            relay: relay_identity(self.text("relayIdentityB64")),
            share: init.registration().route().share_id(),
            incarnation: Incarnation::new([incarnation; 16]).unwrap(),
        }
    }
    fn limits() -> Limits {
        let capacity =
            |frames| Counts::new(frames, frames * u64::from(OpaqueHeader::MAX_ENCODED_BYTES));
        Limits {
            senders: 2,
            receivers: 15,
            handshakes: crate::share::HandshakeLimits {
                concurrent: 16,
                attempts: crate::share::AttemptRate {
                    burst: 64,
                    refill: Duration::from_millis(100),
                },
            },
            sessions: SESSION_LIMIT,
            retained_flows_per_connection: SESSION_LIMIT,
            retirement: RetirementPolicy::PhysicalRelease,
            delivery: crate::flow::Limits::new(
                capacity(16),
                capacity(8),
                capacity(1),
                Duration::from_millis(SETTLEMENT_BUDGET),
            )
            .unwrap(),
        }
    }
    fn relay(&self) -> Relay {
        let (relay, step) = Relay::restore(
            self.identity(1),
            Self::limits(),
            None,
            Trace::default(),
            self.at,
        )
        .unwrap();
        assert!(step.outputs.is_empty());
        relay
    }
    fn control(
        &self,
        relay: &mut Relay,
        connection: ConnectionRef,
        field: &str,
        at: UnixMillis,
    ) -> RelayStep {
        let frame = self.frame(field);
        match crate::ingress::Control::inspect(connection, &frame) {
            crate::ingress::Control::Authorize(request) => {
                let mut begin = relay.handle(Input::Authorizing(&request), at);
                if begin.refusal.is_some() {
                    return begin;
                }
                let mut step = relay.handle(
                    Input::Register(request.resolve(
                        crate::access::RegistrationDecision::Granted(
                            crate::access::Attribution::Anonymous,
                        ),
                        at,
                    )),
                    at,
                );
                begin.outputs.append(&mut step.outputs);
                step.outputs = begin.outputs;
                step
            }
            crate::ingress::Control::Ready(input) => relay.handle(input, at),
        }
    }
    fn begin_registration(&self, relay: &mut Relay) -> Work {
        work(&self.upload(relay))
    }
    fn upload(&self, relay: &mut Relay) -> RelayStep {
        let sender = connection(1);
        assert_eq!(
            relay.handle(Input::Connected(sender), self.at).refusal,
            None
        );
        let step = self.control(relay, sender, "registerInitB64", self.at);
        assert!(
            matches!(step.outputs.as_slice(), [Output::ChallengeNeeded(value)] if value.connection == sender)
        );
        let seed = challenge_seed(self.text("challengeIdB64"), self.text("challengeNonceB64"));
        assert_eq!(
            relay
                .handle(
                    Input::Challenge {
                        request: challenge(&step),
                        seed
                    },
                    self.at
                )
                .refusal,
            None
        );
        assert!(
            self.control(relay, sender, "registerProofB64", self.at)
                .outputs
                .is_empty()
        );
        self.control(relay, sender, "descriptorUploadB64", self.at)
    }
    fn register(&self, relay: &mut Relay) -> Record {
        let durable = self.begin_registration(relay);
        assert!(matches!(durable.operation, Storage::Register { .. }));
        let step = complete(relay, &durable, self.at);
        assert!(step.outputs.iter().any(|output| matches!(
            output,
            Output::Send {
                control: Control::Registered(_),
                ..
            }
        )));
        next_record(&durable)
    }
    fn join(&self, relay: &mut Relay, receiver: u64) -> (SessionKey, [FlowKey; 2]) {
        self.join_connection(relay, connection(receiver))
    }
    fn join_connection(
        &self,
        relay: &mut Relay,
        receiver: ConnectionRef,
    ) -> (SessionKey, [FlowKey; 2]) {
        assert_eq!(
            relay.handle(Input::Connected(receiver), self.at).refusal,
            None
        );
        let step = self.control(relay, receiver, "joinB64", self.at);
        let key = step
            .outputs
            .iter()
            .find_map(|output| match output {
                Output::Send {
                    control: Control::Descriptor { session, .. },
                    ..
                } => Some(*session),
                _ => None,
            })
            .expect("receiver descriptor");
        let flows: Vec<_> = step
            .outputs
            .iter()
            .filter_map(|output| match output {
                Output::Send {
                    control: Control::Grant(grant),
                    ..
                } => Some(grant.flow),
                _ => None,
            })
            .collect();
        assert_eq!(flows.len(), 2);
        (key, [flows[0], flows[1]])
    }
    fn prepare_stop(&self, relay: &mut Relay) {
        self.prepare_stop_on(relay, connection(99));
    }
    fn prepare_stop_on(&self, relay: &mut Relay, target: ConnectionRef) {
        let at = UnixMillis(unix_seconds(self.text("stopExpiresAt")).start().0 - STOP_BUDGET - 1);
        assert_eq!(relay.handle(Input::Connected(target), at).refusal, None);
        let step = self.control(relay, target, "stopInitB64", at);
        assert!(matches!(
            step.outputs.as_slice(),
            [Output::ChallengeNeeded(_)]
        ));
        let seed = challenge_seed(
            self.text("stopChallengeIdB64"),
            self.text("stopChallengeNonceB64"),
        );
        assert_eq!(
            relay
                .handle(
                    Input::Challenge {
                        request: challenge(&step),
                        seed
                    },
                    at
                )
                .refusal,
            None
        );
    }
    fn begin_resume(&self, relay: &mut Relay, slot: u64) -> UnixMillis {
        let at = UnixMillis(
            unix_seconds(self.text("resumeExpiresAt")).start().0 - REGISTRATION_BUDGET - 1,
        );
        let _ = relay.handle(Input::Connected(connection(slot)), at);
        let _ = self.control(relay, connection(slot), "resumeInitB64", at);
        let requested = self.control(relay, connection(slot), "resumeCredentialB64", at);
        let seed = challenge_seed(
            self.text("resumeChallengeIdB64"),
            self.text("resumeChallengeNonceB64"),
        );
        assert_eq!(
            relay
                .handle(
                    Input::Challenge {
                        request: challenge(&requested),
                        seed
                    },
                    at
                )
                .refusal,
            None
        );
        at
    }
    fn stop(&self, relay: &mut Relay) -> RelayStep {
        self.control(relay, connection(99), "stopProofB64", self.at)
    }
}

fn connection(id: u64) -> ConnectionRef {
    ConnectionRef {
        id: NonZeroU64::new(id).unwrap(),
        generation: NonZeroU64::new(1).unwrap(),
    }
}
fn challenge(step: &RelayStep) -> ChallengeRequest {
    step.outputs
        .iter()
        .find_map(|output| match output {
            Output::ChallengeNeeded(request) => Some(*request),
            _ => None,
        })
        .expect("challenge requested")
}
fn work(step: &RelayStep) -> Work {
    step.outputs
        .iter()
        .find_map(|output| match output {
            Output::Work(work) => Some(work.clone()),
            _ => None,
        })
        .unwrap_or_else(|| panic!("expected work: {step:?}"))
}
fn complete(relay: &mut Relay, work: &Work, at: UnixMillis) -> RelayStep {
    relay.handle(
        Input::Completed {
            id: work.id,
            result: WorkResult::Complete,
        },
        at,
    )
}
fn next_record(work: &Work) -> Record {
    match &work.operation {
        Storage::CompareExchange {
            next: Some(record), ..
        } => **record,
        Storage::Register { ownership, .. } => Record::Published(**ownership),
        Storage::CompareExchange { next: None, .. } => panic!("expected stored record"),
    }
}
fn receive(relay: &mut Relay, key: SessionKey, at: UnixMillis) -> ReceivedFrame {
    receive_from(relay, key, key.receiver(), at)
}

fn receive_from(
    relay: &mut Relay,
    key: SessionKey,
    source: ConnectionRef,
    at: UnixMillis,
) -> ReceivedFrame {
    let mut writer = Writer::<21>::with_header(*b"WS2O", 0);
    writer
        .put(key.wire_id().as_bytes())
        .put(&1_u32.to_be_bytes())
        .put(&[1]);
    let header = OpaqueHeader::decode(&writer.into_frame()).unwrap();
    let step = relay.handle(Input::Frame { source, header }, at);
    step.outputs
        .into_iter()
        .find_map(|output| match output {
            Output::Received(receipt) => Some(receipt),
            _ => None,
        })
        .expect("accepted payload receipt")
}
fn activate(relay: &mut Relay, key: SessionKey, at: UnixMillis) {
    let mut writer = Writer::<16>::with_header(*b"WS2M", 0);
    writer.put(key.wire_id().as_bytes());
    let frame = SessionAdmitted::decode(&writer.into_frame()).unwrap();
    assert_eq!(
        relay
            .handle(
                Input::Admitted {
                    sender: key.sender(),
                    frame
                },
                at
            )
            .refusal,
        None
    );
}

#[test]
fn publication_waits_for_final_durability_and_retries_exact_work() {
    let fixture = Fixture::new();
    let mut relay = fixture.relay();
    let durable = fixture.begin_registration(&mut relay);
    assert_eq!(
        relay
            .handle(Input::Connected(connection(2)), fixture.at)
            .refusal,
        None
    );
    let join = fixture.control(&mut relay, connection(2), "joinB64", fixture.at);
    assert!(!join.outputs.iter().any(|output| matches!(
        output,
        Output::Send {
            control: Control::Descriptor { .. },
            ..
        }
    )));
    let retry = relay.handle(
        Input::Completed {
            id: durable.id,
            result: WorkResult::Uncertain,
        },
        fixture.at,
    );
    assert!(matches!(retry.outputs.as_slice(), [Output::Retry(id)] if *id == durable.id));
    let resent = work(&relay.handle(Input::Retry(durable.id), fixture.at));
    assert_eq!(resent, durable);
    assert!(
        complete(&mut relay, &durable, fixture.at)
            .outputs
            .iter()
            .any(|output| matches!(
                output,
                Output::Send {
                    control: Control::Registered(_),
                    ..
                }
            ))
    );
}

#[test]
fn stop_revokes_pending_receipts_and_waits_for_unsubmitted_queue_discard() {
    let fixture = Fixture::new();
    let mut relay = fixture.relay();
    fixture.prepare_stop(&mut relay);
    fixture.register(&mut relay);
    let (key, flows) = fixture.join(&mut relay, 2);
    let receipt = receive(&mut relay, key, fixture.at);
    let stop = fixture.stop(&mut relay);
    assert!(
        !stop
            .outputs
            .iter()
            .any(|output| matches!(output, Output::Discard(_) | Output::Close(_)))
    );
    let intent = work(&stop);
    let mut called = false;
    let refused = relay.submit(&receipt, fixture.at, |_| {
        called = true;
        Submission::Complete
    });
    assert!(refused.refusal.is_some());
    assert!(!called);
    let cleanup = complete(&mut relay, &intent, fixture.at);
    assert!(
        cleanup
            .outputs
            .iter()
            .any(|output| matches!(output, Output::Discard(_)))
    );
    assert!(!cleanup.outputs.iter().any(|output| matches!(
        output,
        Output::Work(_)
            | Output::Send {
                control: Control::Stopped(_),
                ..
            }
    )));
    let disconnected = relay.handle(Input::Disconnected(key.sender()), fixture.at);
    assert!(
        !disconnected
            .outputs
            .iter()
            .any(|output| matches!(output, Output::Work(_)))
    );
    let first = relay.handle(Input::Discarded(flows[0]), fixture.at);
    assert!(
        !first
            .outputs
            .iter()
            .any(|output| matches!(output, Output::Work(_)))
    );
    let committed = work(&relay.handle(Input::Discarded(flows[1]), fixture.at));
    let acknowledged = complete(&mut relay, &committed, fixture.at);
    assert!(acknowledged.outputs.iter().any(|output| matches!(output, Output::Send { connection: target, control: Control::Stopped(_) } if *target == connection(99))));
    assert!(
        relay
            .handle(
                Input::Completed {
                    id: intent.id,
                    result: WorkResult::Complete
                },
                fixture.at
            )
            .outputs
            .is_empty()
    );
}

#[test]
fn cancellation_keeps_submitted_occupancy_and_does_not_close_a_shared_sender() {
    let fixture = Fixture::new();
    let mut relay = fixture.relay();
    fixture.register(&mut relay);
    let (first, flows) = fixture.join(&mut relay, 2);
    let (sibling, _) = fixture.join(&mut relay, 3);
    let receipt = receive(&mut relay, first, fixture.at);
    assert_eq!(
        relay
            .submit(&receipt, fixture.at, |_| Submission::Complete)
            .refusal,
        None
    );
    let cancelled = relay.handle(
        Input::Cancel {
            participant: first.receiver(),
            session: first.wire_id(),
        },
        fixture.at,
    );
    assert_eq!(
        cancelled
            .outputs
            .iter()
            .filter(|output| matches!(output, Output::Discard(_)))
            .count(),
        2
    );
    assert!(
        !cancelled
            .outputs
            .iter()
            .any(|output| matches!(output, Output::Close(target) if *target == first.sender()))
    );
    let early = relay.handle(
        Input::Settled {
            connection: first.sender(),
            session: flows[0].session().wire_id(),
            total: Counts::new(1, 21),
        },
        fixture.at,
    );
    assert_eq!(
        early.refusal,
        Some(Error::Flow(crate::flow::Refusal::CleanupPending))
    );
    for flow in flows {
        assert_eq!(
            relay.handle(Input::Discarded(flow), fixture.at).refusal,
            None
        );
    }
    let settled = relay.handle(
        Input::Settled {
            connection: first.sender(),
            session: flows[0].session().wire_id(),
            total: Counts::new(1, 21),
        },
        fixture.at,
    );
    assert_eq!(settled.refusal, None);
    assert!(
        settled
            .outputs
            .iter()
            .any(|output| matches!(output, Output::Close(target) if *target == first.receiver()))
    );
    assert!(
        !settled
            .outputs
            .iter()
            .any(|output| matches!(output, Output::Close(target) if *target == first.sender()))
    );
    let receipt = receive(&mut relay, sibling, fixture.at);
    assert_eq!(
        relay
            .submit(&receipt, fixture.at, |_| Submission::Complete)
            .refusal,
        None
    );
}

#[test]
fn merged_deadline_expires_before_a_refused_input_without_losing_cleanup() {
    let fixture = Fixture::new();
    let mut relay = fixture.relay();
    fixture.register(&mut relay);
    let (key, _) = fixture.join(&mut relay, 2);
    let deadline = relay.deadline().unwrap();
    let step = relay.handle(
        Input::Cancel {
            participant: connection(7),
            session: key.wire_id(),
        },
        deadline,
    );
    assert!(step.refusal.is_some());
    assert!(
        step.outputs
            .iter()
            .any(|output| matches!(output, Output::Discard(_)))
    );
    let later = relay.handle(Input::Tick, UnixMillis(deadline.0 + SETTLEMENT_BUDGET));
    assert!(
        later
            .outputs
            .iter()
            .any(|output| matches!(output, Output::Close(_)))
    );
}

#[test]
fn fifo_refuses_out_of_order_handoff_and_uncertain_handoff_never_refunds() {
    let fixture = Fixture::new();
    let mut relay = fixture.relay();
    fixture.register(&mut relay);
    let (key, flows) = fixture.join(&mut relay, 2);
    assert_eq!(
        relay
            .handle(
                Input::Grant {
                    flow: flows[0],
                    credit: Counts::new(1, 21)
                },
                fixture.at
            )
            .refusal,
        None
    );
    let first = receive(&mut relay, key, fixture.at);
    let second = receive(&mut relay, key, fixture.at);
    let refused = relay.submit(&second, fixture.at, |_| panic!("out of order callback"));
    assert_eq!(
        refused.refusal,
        Some(Error::Flow(crate::flow::Refusal::SubmissionOrder))
    );
    assert_eq!(
        relay
            .submit(&first, fixture.at, |_| Submission::Complete)
            .refusal,
        None
    );
    let failed = relay.submit(&second, fixture.at, |_| Submission::Uncertain);
    assert!(
        failed
            .outputs
            .iter()
            .any(|output| matches!(output, Output::Close(value) if *value == key.sender()))
    );
}

#[test]
fn native_actor_can_move_between_executor_threads() {
    fn assert_send<T: Send>() {}
    assert_send::<Relay>();
}

#[path = "session_ingress_tests.rs"]
mod session_ingress;

#[path = "ordering_tests.rs"]
mod ordering;

#[path = "ownership_tests.rs"]
mod ownership;

#[path = "recovery_tests.rs"]
mod recovery;

#[path = "liveness_tests.rs"]
mod liveness;

#[path = "capacity_tests.rs"]
mod capacity;

#[path = "metadata_tests.rs"]
mod metadata;

#[path = "settlement_tests.rs"]
mod settlement;

#[path = "retirement_tests.rs"]
mod retirement;

#[cfg(feature = "hibernation")]
#[path = "hibernation_tests.rs"]
mod hibernation;

#[path = "access_tests.rs"]
mod access;

#[path = "stopping_tests.rs"]
mod stopping;

#[cfg(feature = "hibernation")]
fn snapshot_all(relay: &Relay) -> Vec<ConnectionSnapshot> {
    relay
        .established_connections()
        .map(|conn| {
            let encoded = relay.snapshot_connection(conn).unwrap().unwrap().encode();
            ConnectionSnapshot::decode(&encoded, relay.limits).unwrap()
        })
        .collect()
}

fn assert_receiver_capacity_refused(
    fixture: &Fixture,
    relay: &mut Relay,
    candidate: ConnectionRef,
    now: UnixMillis,
) {
    assert_eq!(relay.handle(Input::Connected(candidate), now).refusal, None);
    let step = fixture.control(relay, candidate, "joinB64", now);
    assert_eq!(step.refusal, Some(Error::Capacity));
    assert!(step.outputs.iter().any(|output| matches!(output,
        Output::Send { connection, control: Control::Error(crate::error_frame::ErrorFrame::Admission(retry)) }
            if *connection == candidate && *retry == admission::ADMISSION_RETRY)));
    let _ = relay.handle(Input::Closed(candidate), now);
}

// Keep scenario assertions independent of the registry's storage representation.
fn ledger_of(relay: &Relay, connection: ConnectionRef) -> &crate::flow::ConnectionLedger<Journal> {
    relay.generations.ledger(&connection).unwrap()
}

#[test]
fn challenge_never_consults_role_gate() {
    struct ForbidGate;
    impl RoleGate for ForbidGate {
        fn admit(&mut self, _connection: ConnectionRef, _request: RoleRequest<'_>) -> RoleDecision {
            panic!("Input::Challenge must not consult RoleGate")
        }
    }

    let fixture = Fixture::new();
    let mut relay = fixture.relay();
    let sender = connection(1);
    assert_eq!(
        relay.handle(Input::Connected(sender), fixture.at).refusal,
        None
    );
    let step = fixture.control(&mut relay, sender, "registerInitB64", fixture.at);
    let request = challenge(&step);
    let seed = challenge_seed(
        fixture.text("challengeIdB64"),
        fixture.text("challengeNonceB64"),
    );
    let issued = relay.handle_with(
        Input::Challenge { request, seed },
        fixture.at,
        &mut ForbidGate,
    );
    assert_eq!(issued.refusal, None);
    assert!(issued.outputs.iter().any(|output| matches!(
        output,
        Output::Send {
            connection: target,
            control: Control::Challenge(_),
        } if *target == sender
    )));
}

#[test]
#[should_panic(expected = "admission lifecycle action must be consumed by its gated caller")]
fn action_traps_ungated_admission_action() {
    let fixture = Fixture::new();
    let mut relay = fixture.relay();
    let sender = connection(1);
    let init = RegisterInit::decode(&fixture.frame("registerInitB64")).unwrap();
    let deadline = fixture
        .at
        .saturating_add(Duration::from_millis(REGISTRATION_BUDGET));
    let mut step = RelayStep::default();
    let effects = relay.handle_lifecycle(
        crate::lifecycle::Event::Reserve {
            connection: sender,
            init,
            attribution: crate::access::Attribution::Anonymous,
            deadline,
        },
        fixture.at,
        &mut step,
    );
    relay.action(effects.action, Some(sender), fixture.at, &mut step);
}

#[test]
#[should_panic(expected = "admission lifecycle events must go through their gated callers")]
fn lifecycle_event_traps_admission_event() {
    let fixture = Fixture::new();
    let mut relay = fixture.relay();
    let sender = connection(1);
    let init = RegisterInit::decode(&fixture.frame("registerInitB64")).unwrap();
    let deadline = fixture
        .at
        .saturating_add(Duration::from_millis(REGISTRATION_BUDGET));
    let mut step = RelayStep::default();
    relay.lifecycle_event(
        crate::lifecycle::Event::Reserve {
            connection: sender,
            init,
            attribution: crate::access::Attribution::Anonymous,
            deadline,
        },
        Some(sender),
        fixture.at,
        &mut step,
    );
}
