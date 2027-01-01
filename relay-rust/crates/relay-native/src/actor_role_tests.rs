use super::{ActorStartup, Attachments, Event, Frozen, Generation, Recovery, Runtime, read};
use crate::{
    connection::{self, Admission, Capacity, CapacityTier, Closure, ConnectionLimits, Writer},
    node::access::Policy,
    storage::Database,
    test_support::{Fixture, connection as reference},
};
use std::{
    collections::VecDeque,
    net::{IpAddr, Ipv4Addr},
    sync::{Arc, Mutex, atomic::AtomicU64},
    time::Duration,
};
use tokio::{
    sync::{mpsc, watch},
    time::timeout,
};
use windshare_relay_core::{
    challenge::ChallengeSeed,
    clock::UnixMillis,
    error_frame::ErrorFrame,
    identifiers::ShareId,
    registration::{RegisterInit, RegistrationMode},
    share::RoleRequest,
};

const TEST_BUDGET: Duration = Duration::from_secs(3);
const FIRST_FRAME_TIMEOUT_MS: u64 = 10_000;
const RESUME_HANDSHAKE_BUDGET_MS: u64 = 5_000;
const SOURCE: IpAddr = IpAddr::V4(Ipv4Addr::new(192, 0, 2, 1));

struct RoleHarness {
    now: Arc<AtomicU64>,
    tx: mpsc::Sender<Event>,
    node: Runtime,
}

impl RoleHarness {
    async fn release(&self, id: u64) -> connection::observation::Protocol {
        let (reply, received) = tokio::sync::oneshot::channel();
        self.tx
            .send(Event::Disconnected(reference(id)))
            .await
            .unwrap();
        self.tx
            .send(Event::Closed(reference(id), reply))
            .await
            .unwrap();
        timeout(TEST_BUDGET, received).await.unwrap().unwrap()
    }

    async fn send(&self, id: u64, frame: Vec<u8>) {
        self.tx
            .send(Event::Control(reference(id), frame))
            .await
            .unwrap();
    }

    async fn connect(
        &self,
        capacity: &Arc<Capacity>,
        id: u64,
        share: ShareId,
        tier: CapacityTier,
        now: UnixMillis,
    ) -> (Arc<Admission>, Writer, watch::Receiver<Closure>) {
        let lease = capacity
            .accept(SOURCE, share, reference(id), now, tier)
            .unwrap();
        let (port, writer, closure) =
            connection::channel(reference(id), Arc::clone(&lease), self.node.clone());
        self.tx
            .send(Event::Connected(reference(id), Box::new(port)))
            .await
            .unwrap();
        (lease, writer, closure)
    }
}

fn resume_now(fixture: &Fixture) -> UnixMillis {
    UnixMillis(
        fixture.0["resumeExpiresAt"]
            .as_str()
            .unwrap()
            .parse::<u64>()
            .unwrap()
            * 1000
            - RESUME_HANDSHAKE_BUDGET_MS
            - 1,
    )
}

fn resume_seed(fixture: &Fixture) -> ChallengeSeed {
    ChallengeSeed::new(
        fixture.bytes("resumeChallengeIdB64").try_into().unwrap(),
        fixture.bytes("resumeChallengeNonceB64").try_into().unwrap(),
    )
    .unwrap()
}

fn unit_capacity(now: UnixMillis) -> Arc<Capacity> {
    Capacity::new(
        ConnectionLimits {
            senders: 1,
            receivers: 1,
            controls: 4,
            senders_per_source: 1,
            receivers_per_source: 1,
            controls_per_source: 4,
        },
        crate::config::CONNECTION_ATTEMPTS,
        now,
    )
    .unwrap()
}

async fn with_role_actor(
    node: Runtime,
    fixture: &Fixture,
    at: UnixMillis,
    seeds: Vec<ChallengeSeed>,
    exercise: impl AsyncFnOnce(&RoleHarness),
) {
    let dir = tempfile::tempdir().unwrap();
    let store = Database::open(&dir.path().join("node.sqlite"), fixture.identity().relay).unwrap();
    let generation = Generation::new(fixture.identity(), store.clone());
    let environment = Frozen {
        now: Arc::new(AtomicU64::new(at.0)),
        seeds: Arc::new(Mutex::new(VecDeque::from(seeds))),
    };
    let now = Arc::clone(&environment.now);
    let (tx, inbox) = mpsc::channel(16);
    let actor = tokio::spawn(
        generation.track(
            ActorStartup {
                store: store.clone(),
                environment,
                inbox,
                attachments: Arc::new(Attachments::with_first_socket()),
                generation: generation.clone(),
                recovery: Recovery::vacant(&store),
                node: node.clone(),
            }
            .load(),
        ),
    );
    let harness = RoleHarness { now, tx, node };
    exercise(&harness).await;
    drop(harness);
    timeout(TEST_BUDGET, actor).await.unwrap().unwrap().unwrap();
}

async fn assert_closed(writer: &mut Writer) {
    assert_eq!(timeout(TEST_BUDGET, writer.recv()).await.unwrap(), None);
}

async fn assert_refused(writer: &mut Writer, expected: ErrorFrame) {
    assert_eq!(read(writer).await, expected.encode());
    assert_closed(writer).await;
}

#[tokio::test]
async fn resume_intent_survives_disconnect_before_credential() {
    use connection::observation::{Decision, Operation};
    let fixture = Fixture::new();
    let at = resume_now(&fixture);
    let share = fixture.identity().share;
    let capacity = unit_capacity(at);
    with_role_actor(Runtime::default(), &fixture, at, vec![], async |harness| {
        let (_lease, _writer, _) = harness
            .connect(&capacity, 1, share, CapacityTier::Standard, at)
            .await;
        harness.send(1, fixture.bytes("resumeInitB64")).await;
        let pending = harness.release(1).await;
        assert_eq!(pending.operation, Some(Operation::Resume));
        assert_eq!(pending.decision, Decision::Pending);
        assert_eq!(harness.node.metrics.lifecycle().owner_resumed.get(), 0);
    })
    .await;
}

#[tokio::test]
async fn misrouted_join_counts_the_same_not_found_as_the_release_receipt() {
    use connection::observation::{Decision, Operation};
    let fixture = Fixture::new();
    let at = fixture.now(false);
    let share = fixture.identity().share;
    let capacity = unit_capacity(at);
    with_role_actor(Runtime::default(), &fixture, at, vec![], async |harness| {
        let (_lease, mut writer, _) = harness
            .connect(&capacity, 2, share, CapacityTier::Standard, at)
            .await;
        let mut join = fixture.bytes("joinB64");
        let offset = join
            .windows(share.as_bytes().len())
            .position(|window| window == share.as_bytes())
            .unwrap();
        join[offset] ^= 1;
        harness.send(2, join).await;
        assert_refused(&mut writer, ErrorFrame::NotFound).await;
        let miss = harness.release(2).await;
        assert_eq!(miss.operation, Some(Operation::Join));
        assert_eq!(miss.decision, Decision::Refused(ErrorFrame::NotFound));
        assert_eq!(harness.node.metrics.lifecycle().join_not_found.get(), 1);
    })
    .await;
}

#[tokio::test]
async fn owner_resume_counts_after_confirmation_not_challenge_or_fresh_publish() {
    let fixture = Fixture::new();
    let at = fixture.now(false);
    let share = fixture.identity().share;
    let capacity = unit_capacity(at);
    with_role_actor(
        Runtime::default(),
        &fixture,
        at,
        vec![fixture.seed(false), resume_seed(&fixture)],
        async |harness| {
            let totals = harness.node.metrics.lifecycle();
            let (lease, mut writer, _) = harness
                .connect(&capacity, 1, share, CapacityTier::Standard, at)
                .await;
            harness.send(1, fixture.bytes("registerInitB64")).await;
            let _challenge = read(&mut writer).await;
            harness.send(1, fixture.bytes("registerProofB64")).await;
            harness.send(1, fixture.bytes("descriptorUploadB64")).await;
            let _registered = read(&mut writer).await;
            let owner = harness.release(1).await;
            assert_eq!(
                owner.decision,
                connection::observation::Decision::Registered
            );
            assert_eq!(totals.owner_detached.get(), 1);
            assert_eq!(totals.owner_resumed.get(), 0);
            drop((lease, writer));
            let now = resume_now(&fixture);
            harness
                .now
                .store(now.0, std::sync::atomic::Ordering::SeqCst);
            let (_lease, mut writer, _) = harness
                .connect(&capacity, 2, share, CapacityTier::Standard, now)
                .await;
            harness.send(2, fixture.bytes("resumeInitB64")).await;
            harness.send(2, fixture.bytes("resumeCredentialB64")).await;
            let _challenge = read(&mut writer).await;
            assert_eq!(totals.owner_resumed.get(), 0);
            harness.send(2, fixture.bytes("resumeProofB64")).await;
            let _registered = read(&mut writer).await;
            assert_eq!(totals.owner_resumed.get(), 1);
        },
    )
    .await;
}

#[tokio::test]
async fn unauthenticated_resume_and_vacant_join_never_occupy_host_role_pools() {
    let fixture = Fixture::new();
    let share = fixture.identity().share;
    let init = RegisterInit::decode(&fixture.bytes("registerInitB64")).unwrap();
    let at = resume_now(&fixture);
    let node = Runtime::default();
    node.access
        .configure(Policy {
            anonymous: false,
            ..Policy::default()
        })
        .unwrap();
    let capacity = unit_capacity(at);

    with_role_actor(
        node,
        &fixture,
        at,
        vec![resume_seed(&fixture)],
        async |harness| {
            // 1) A 1-frame RESUME_INIT and 2-frame vacant RESUME probe stay in Control.
            let (probe, mut writer, _) = harness
                .connect(&capacity, 10, share, CapacityTier::Anonymous, at)
                .await;
            harness.send(10, fixture.bytes("resumeInitB64")).await;
            harness.send(10, fixture.bytes("resumeCredentialB64")).await;
            let _challenge = read(&mut writer).await;
            let snap = capacity.snapshot();
            assert_eq!((snap.senders.in_use, snap.controls.in_use), (0, 1));
            harness.send(10, fixture.bytes("resumeProofB64")).await;
            assert_refused(&mut writer, ErrorFrame::NotFound).await;
            let probe_info = harness.release(10).await;
            assert_eq!(
                probe_info.operation,
                Some(connection::observation::Operation::Resume)
            );
            let totals = harness.node.metrics.lifecycle();
            assert_eq!(totals.join_not_found.get(), 0);
            assert_eq!(totals.owner_resumed.get(), 0);
            drop(probe);

            // 2) With both host role pools full, denied anonymous REGISTER and vacant
            //    JOIN still return AccessDenied / NotFound without inflating refusals.
            let held_sender = capacity
                .accept(SOURCE, share, reference(1), at, CapacityTier::Standard)
                .unwrap();
            held_sender
                .promote_role(
                    RoleRequest::Sender {
                        mode: RegistrationMode::Fresh,
                        registration: init.registration(),
                    },
                    CapacityTier::Standard,
                )
                .unwrap();
            let held_receiver = capacity
                .accept(SOURCE, share, reference(2), at, CapacityTier::Standard)
                .unwrap();
            held_receiver
                .promote_role(RoleRequest::Receiver, CapacityTier::Standard)
                .unwrap();

            for (id, frame, expected) in [
                (
                    11,
                    fixture.bytes("registerInitB64"),
                    ErrorFrame::AccessDenied,
                ),
                (12, fixture.bytes("joinB64"), ErrorFrame::NotFound),
            ] {
                let (lease, mut writer, closure) = harness
                    .connect(&capacity, id, share, CapacityTier::Anonymous, at)
                    .await;
                harness.send(id, frame).await;
                assert_refused(&mut writer, expected).await;
                assert_eq!(*closure.borrow(), Closure::Drain);
                let info = harness.release(id).await;
                assert_eq!(info.role, None);
                assert_eq!(
                    info.decision,
                    connection::observation::Decision::Refused(expected)
                );
                if expected == ErrorFrame::NotFound {
                    assert_eq!(
                        info.operation,
                        Some(connection::observation::Operation::Join)
                    );
                }
                drop(lease);
            }
            assert_eq!(totals.join_not_found.get(), 1);
            assert_eq!(totals.owner_detached.get(), 0);
            let after = capacity.snapshot();
            assert_eq!(
                (after.senders.refusals(), after.receivers.refusals()),
                (0, 0)
            );
            drop((held_sender, held_receiver));
        },
    )
    .await;
}

#[tokio::test]
async fn host_capacity_refusal_flushes_admission_error_with_refusal_close_and_keeps_stop_in_control()
 {
    let fixture = Fixture::new();
    let share = fixture.identity().share;
    let init = RegisterInit::decode(&fixture.bytes("registerInitB64")).unwrap();
    let at = fixture.now(false);
    let capacity = unit_capacity(at);

    with_role_actor(
        Runtime::default(),
        &fixture,
        at,
        vec![fixture.seed(false), resume_seed(&fixture)],
        async |harness| {
            let held_sender = capacity
                .accept(SOURCE, share, reference(1), at, CapacityTier::Standard)
                .unwrap();
            held_sender
                .promote_role(
                    RoleRequest::Sender {
                        mode: RegistrationMode::Fresh,
                        registration: init.registration(),
                    },
                    CapacityTier::Standard,
                )
                .unwrap();

            let (refused, mut writer, closure) = harness
                .connect(&capacity, 20, share, CapacityTier::Standard, at)
                .await;
            harness.send(20, fixture.bytes("registerInitB64")).await;
            assert_refused(
                &mut writer,
                ErrorFrame::Admission(crate::config::ADMISSION_RETRY),
            )
            .await;
            assert_eq!(*closure.borrow(), Closure::Refuse);
            assert_eq!(harness.node.snapshot().admission_refusals, 1);
            assert_eq!(capacity.snapshot().senders.refusals(), 1);
            drop(refused);

            let (stop, mut stop_writer, _) = harness
                .connect(&capacity, 21, share, CapacityTier::Standard, at)
                .await;
            harness.send(21, fixture.bytes("stopInitB64")).await;
            let _stop_challenge = read(&mut stop_writer).await;
            harness.send(21, fixture.bytes("joinB64")).await;
            assert_closed(&mut stop_writer).await;
            assert_eq!(capacity.snapshot().receivers.refusals(), 0);
            drop((stop, held_sender));
        },
    )
    .await;
}

#[tokio::test]
async fn full_share_flushes_admission_before_close_and_accepts_a_later_stop() {
    let fixture = Fixture::new();
    let share = fixture.identity().share;
    let stop_at = fixture.now(true);
    // Open the full control burst one first-frame timeout before `stop_at` so
    // expiry happens deterministically without evicting live waiters early.
    let at = UnixMillis(stop_at.0 - FIRST_FRAME_TIMEOUT_MS);
    // Keep host and source limits out of the way so only this share can refuse.
    let limits = ConnectionLimits::default();
    let capacity = Capacity::new(
        ConnectionLimits {
            controls_per_source: limits.controls,
            ..limits
        },
        crate::config::CONNECTION_ATTEMPTS,
        at,
    )
    .unwrap();
    let slots = crate::config::limits().handshakes.concurrent as u64;
    with_role_actor(
        Runtime::default(),
        &fixture,
        at,
        vec![fixture.seed(true)],
        async |harness| {
            let mut visitors = Vec::new();
            for id in 1..=slots {
                visitors.push(
                    harness
                        .connect(&capacity, id, share, CapacityTier::Standard, at)
                        .await,
                );
            }
            let refused = slots + 1;
            let (_, mut writer, closure) = harness
                .connect(&capacity, refused, share, CapacityTier::Owner, at)
                .await;
            assert_refused(
                &mut writer,
                ErrorFrame::Admission(crate::config::ADMISSION_RETRY),
            )
            .await;
            assert_eq!(*closure.borrow(), Closure::Refuse);
            assert_eq!(harness.node.snapshot().admission_refusals, 1);

            // Live waiters remain open until their normal first-frame timeout,
            // then release their control slots on close before async disconnects.
            harness
                .now
                .store(stop_at.0, std::sync::atomic::Ordering::SeqCst);
            let retry = refused + 1;
            let (_, mut retry_writer, retry_closure) = harness
                .connect(&capacity, retry, share, CapacityTier::Owner, stop_at)
                .await;
            for (_, visitor_writer, visitor_closure) in &mut visitors {
                assert_closed(visitor_writer).await;
                assert_eq!(*visitor_closure.borrow(), Closure::Drain);
            }
            assert_eq!(
                harness.release(1).await.close,
                Some(connection::observation::ProtocolClose::Handshake(
                    windshare_relay_core::handshake::CloseReason::Expired
                ))
            );
            assert_eq!(*retry_closure.borrow(), Closure::Open);
            assert_eq!(harness.node.snapshot().admission_refusals, 1);
            harness.send(retry, fixture.bytes("stopInitB64")).await;
            assert_eq!(
                read(&mut retry_writer).await,
                fixture.bytes("stopChallengeB64")
            );

            let later = retry + 1;
            let (_, mut writer, _) = harness
                .connect(&capacity, later, share, CapacityTier::Standard, stop_at)
                .await;
            harness.send(later, fixture.bytes("joinB64")).await;
            assert_refused(&mut writer, ErrorFrame::NotFound).await;
            assert_eq!(harness.node.snapshot().admission_refusals, 1);
        },
    )
    .await;
}

#[tokio::test]
async fn join_session_install_refusal_uses_fast_refusal_close() {
    let fixture = Fixture::new();
    let share = fixture.identity().share;
    let at = fixture.now(false);
    let capacity = unit_capacity(at);

    with_role_actor(
        Runtime::default(),
        &fixture,
        at,
        vec![fixture.seed(false)],
        async |harness| {
            let (sender, mut sender_writer, _) = harness
                .connect(&capacity, 1, share, CapacityTier::Standard, at)
                .await;
            harness.send(1, fixture.bytes("registerInitB64")).await;
            let _challenge = read(&mut sender_writer).await;
            harness.send(1, fixture.bytes("registerProofB64")).await;
            harness.send(1, fixture.bytes("descriptorUploadB64")).await;
            let _registered = read(&mut sender_writer).await;

            // Wire-valid JOIN whose declared byte capacity is below startup_grant
            // fails during install_session and must still use 500ms Closure::Refuse.
            let mut undersized = fixture.bytes("joinB64");
            let offset =
                undersized.len() - windshare_relay_core::flow::ReceiveCapacity::ENCODED_BYTES;
            undersized[offset..offset + 8].copy_from_slice(&1_u64.to_be_bytes());
            undersized[offset + 8..].copy_from_slice(&1_u64.to_be_bytes());
            let (receiver, mut receiver_writer, closure) = harness
                .connect(&capacity, 2, share, CapacityTier::Standard, at)
                .await;
            harness.send(2, undersized).await;
            assert_refused(
                &mut receiver_writer,
                ErrorFrame::Admission(crate::config::ADMISSION_RETRY),
            )
            .await;
            assert_eq!(*closure.borrow(), Closure::Refuse);
            drop((receiver, sender));
        },
    )
    .await;
}

#[tokio::test]
async fn misbound_connection_share_aborts_at_ingress_without_admission_refusal() {
    use crate::test_support::capture_events_async;

    let fixture = Fixture::new();
    let share = fixture.identity().share;
    let wrong_share = ShareId::new([0x7f; 12]).unwrap();
    assert_ne!(wrong_share, share);
    let at = fixture.now(false);
    let capacity = Capacity::new(
        ConnectionLimits {
            senders: 2,
            receivers: 2,
            controls: 4,
            senders_per_source: 2,
            receivers_per_source: 2,
            controls_per_source: 4,
        },
        crate::config::CONNECTION_ATTEMPTS,
        at,
    )
    .unwrap();

    let events = capture_events_async(async {
        with_role_actor(
            Runtime::default(),
            &fixture,
            at,
            vec![fixture.seed(false)],
            async |harness| {
                let (sender, mut sender_writer, _) = harness
                    .connect(&capacity, 1, share, CapacityTier::Standard, at)
                    .await;
                harness.send(1, fixture.bytes("registerInitB64")).await;
                let _challenge = read(&mut sender_writer).await;
                harness.send(1, fixture.bytes("registerProofB64")).await;
                harness.send(1, fixture.bytes("descriptorUploadB64")).await;
                let _registered = read(&mut sender_writer).await;

                for (id, frame) in [
                    (20, fixture.bytes("registerInitB64")),
                    (21, fixture.bytes("joinB64")),
                    (22, fixture.bytes("stopInitB64")),
                ] {
                    let (misbound, mut writer, closure) = harness
                        .connect(&capacity, id, wrong_share, CapacityTier::Standard, at)
                        .await;
                    harness.send(id, frame).await;
                    assert_closed(&mut writer).await;
                    assert_eq!(*closure.borrow(), Closure::Abort);
                    drop(misbound);
                }

                assert_eq!(harness.node.snapshot().admission_refusals, 0);
                let cap_snap = capacity.snapshot();
                assert_eq!(cap_snap.controls.in_use, 0);
                assert_eq!(
                    (
                        cap_snap.senders.refusals(),
                        cap_snap.receivers.refusals(),
                        cap_snap.controls.refusals()
                    ),
                    (0, 0, 0)
                );

                // The existing share actor and healthy sender remain unaffected.
                let (receiver, mut receiver_writer, _) = harness
                    .connect(&capacity, 2, share, CapacityTier::Standard, at)
                    .await;
                harness.send(2, fixture.bytes("joinB64")).await;
                assert_eq!(&read(&mut receiver_writer).await[..4], b"WS2D");
                drop((receiver, sender));
            },
        )
        .await;
    })
    .await;

    let mismatch_events = events
        .iter()
        .filter(|entry| entry["fields"]["event"] == "connection_share_mismatch")
        .count();
    assert_eq!(mismatch_events, 3);
}

#[test]
fn host_role_gate_rejects_missing_port_missing_residency_and_share_mismatch() {
    use super::super::ingress::HostRoleGate;
    use crate::test_support::capture_events;
    use std::collections::BTreeMap;
    use windshare_relay_core::share::{RoleDecision, RoleGate};

    let fixture = Fixture::new();
    let share = fixture.identity().share;
    let wrong_share = ShareId::new([0x7f; 12]).unwrap();
    let init = RegisterInit::decode(&fixture.bytes("registerInitB64")).unwrap();

    let residency = Runtime::default()
        .access
        .reserve(
            share,
            windshare_relay_access::Attribution::Anonymous,
            SOURCE,
        )
        .unwrap();
    let mut ports = BTreeMap::new();
    let mut gate = HostRoleGate {
        share,
        residency: Some(&residency),
        ports: &ports,
    };
    let mut decision = RoleDecision::Allow;
    let missing_events = capture_events(|| {
        decision = gate.admit(reference(99), RoleRequest::Receiver);
    });
    assert_eq!(
        decision,
        RoleDecision::Refuse(crate::config::ADMISSION_RETRY)
    );
    assert!(
        missing_events
            .iter()
            .any(|entry| entry["fields"]["event"] == "connection_role_port_missing")
    );

    let (misbound_port, _writer, _closure) =
        connection::test_channel_for(reference(100), wrong_share, Runtime::default());
    ports.insert(reference(100), misbound_port);
    assert_eq!(
        HostRoleGate {
            share,
            residency: None,
            ports: &ports
        }
        .admit(reference(100), RoleRequest::Receiver),
        RoleDecision::Refuse(crate::config::ADMISSION_RETRY)
    );
    let mut gate = HostRoleGate {
        share,
        residency: Some(&residency),
        ports: &ports,
    };
    let mut mismatch_decision = RoleDecision::Allow;
    let mismatch_events = capture_events(|| {
        mismatch_decision = gate.admit(
            reference(100),
            RoleRequest::Sender {
                mode: RegistrationMode::Fresh,
                registration: init.registration(),
            },
        );
    });
    assert_eq!(
        mismatch_decision,
        RoleDecision::Refuse(crate::config::ADMISSION_RETRY)
    );
    assert!(
        mismatch_events
            .iter()
            .any(|entry| entry["fields"]["event"] == "connection_role_invariant_failed")
    );
}

#[tokio::test]
async fn non_first_frame_register_init_closes_without_policy_error() {
    let fixture = Fixture::new();
    let share = fixture.identity().share;
    let at = fixture.now(true);
    let capacity = unit_capacity(at);

    // Even when anonymous registrations are denied by policy, a socket already
    // past its first frame (e.g. awaiting STOP proof) must fail closed on
    // REGISTER_INIT before reaching host policy and without sending AccessDenied.
    let node = Runtime::default();
    node.access
        .configure(Policy {
            anonymous: false,
            ..Policy::default()
        })
        .unwrap();
    with_role_actor(
        node,
        &fixture,
        at,
        vec![fixture.seed(true)],
        async |harness| {
            let (stop, mut stop_writer, _) = harness
                .connect(&capacity, 1, share, CapacityTier::Standard, at)
                .await;
            harness.send(1, fixture.bytes("stopInitB64")).await;
            assert_eq!(
                read(&mut stop_writer).await,
                fixture.bytes("stopChallengeB64")
            );

            harness.send(1, fixture.bytes("registerInitB64")).await;
            assert_closed(&mut stop_writer).await;
            drop(stop);
        },
    )
    .await;
}
