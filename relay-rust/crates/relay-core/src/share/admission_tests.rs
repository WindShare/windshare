use super::*;
use crate::share::{
    AttemptLimiter, AttemptRate, HandshakeLimits,
    admission::{ADMISSION_RETRY, CONTROL_LIFETIME},
};
use std::collections::VecDeque;

fn bounded(fixture: &Fixture, senders: usize, receivers: usize, controls: usize) -> Relay {
    let limits = Limits {
        senders,
        receivers,
        handshakes: HandshakeLimits {
            concurrent: controls,
            ..Fixture::limits().handshakes
        },
        ..Fixture::limits()
    };
    Relay::restore(
        fixture.identity(1),
        limits,
        None,
        Trace::default(),
        fixture.at,
    )
    .unwrap()
    .0
}

fn finish_stop(relay: &mut Relay, initial: RelayStep, now: UnixMillis) -> bool {
    let mut pending: VecDeque<_> = initial.outputs.into();
    let mut acknowledged = false;
    while let Some(output) = pending.pop_front() {
        let next = match output {
            Output::Work(task) => complete(relay, &task, now),
            Output::Discard(flow) => relay.handle(Input::Discarded(flow), now),
            Output::Send {
                control: Control::Stopped(_),
                ..
            } => {
                assert_eq!(relay.lifecycle.phase(), Phase::Stopped);
                acknowledged = true;
                RelayStep::default()
            }
            _ => RelayStep::default(),
        };
        pending.extend(next.outputs);
    }
    acknowledged
}

#[test]
fn full_role_budgets_allow_authenticated_stop_without_refunding_delivery() {
    let fixture = Fixture::new();
    let mut relay = bounded(&fixture, 1, 1, 1);
    fixture.register(&mut relay);
    let (session, flows) = fixture.join(&mut relay, 2);
    submit_frames(&mut relay, session, flows[0], 1, fixture.at);
    assert_eq!(relay.connection_usage().senders, 1);
    assert_eq!(relay.connection_usage().receivers, 1);
    for (index, (expected_role, frames)) in [
        (crate::handshake::ConnectionRole::Receiver, &["joinB64"][..]),
        (
            crate::handshake::ConnectionRole::Sender,
            &["resumeInitB64", "resumeCredentialB64"][..],
        ),
    ]
    .into_iter()
    .enumerate()
    {
        let candidate = connection(10 + index as u64);
        assert_eq!(
            relay
                .handle(Input::Connected(candidate), fixture.at)
                .refusal,
            None
        );
        let mut last = RelayStep::default();
        for &field in frames {
            last = fixture.control(&mut relay, candidate, field, fixture.at);
            assert!(
                !last
                    .outputs
                    .iter()
                    .any(|output| matches!(output, Output::ChallengeNeeded(_) | Output::Work(_)))
            );
        }
        assert_eq!(last.refusal, Some(Error::Capacity));
        assert!(last.outputs.iter().any(|output| matches!(
            output,
            Output::Send {
                connection: target,
                control: Control::Error(crate::error_frame::ErrorFrame::Admission(retry)),
            } if *target == candidate && *retry == ADMISSION_RETRY
        )));
        assert!(relay.observer().0.iter().any(|obs| matches!(
            obs,
            Observation::Relay {
                connection: Some(target),
                decision: RelayDecision::RoleCapacity {
                    role,
                    usage: ConnectionUsage {
                        senders: 1,
                        receivers: 1,
                        controls: 1,
                    },
                },
                ..
            } if *target == candidate && *role == expected_role
        )));
        assert!(!relay.observer().0.iter().any(|obs| matches!(
            obs,
            Observation::Relay {
                connection: Some(target),
                decision: RelayDecision::HostRoleCapacity { .. },
                ..
            } if *target == candidate
        )));
        let _ = relay.handle(Input::Closed(candidate), fixture.at);
    }
    // A duplicate fresh registration on a published share is refused by lifecycle
    // while still in the control pool, without spending sender capacity or a challenge.
    let duplicate_fresh = connection(12);
    assert_eq!(
        relay
            .handle(Input::Connected(duplicate_fresh), fixture.at)
            .refusal,
        None
    );
    let duplicate = fixture.control(&mut relay, duplicate_fresh, "registerInitB64", fixture.at);
    assert!(
        !duplicate
            .outputs
            .iter()
            .any(|output| matches!(output, Output::ChallengeNeeded(_) | Output::Work(_)))
    );
    assert_eq!(relay.connection_usage().senders, 1);
    let _ = relay.handle(Input::Closed(duplicate_fresh), fixture.at);
    fixture.prepare_stop(&mut relay);
    assert_eq!(relay.connection_usage().controls, 1);
    assert_eq!(relay.connection_usage().senders, 1);
    assert_eq!(relay.connection_usage().receivers, 1);
    assert!(relay.generations.ledger(&connection(99)).is_none());
    let stop = fixture.stop(&mut relay);
    assert!(finish_stop(&mut relay, stop, fixture.at));
    assert_eq!(
        ledger_of(&relay, session.sender()).usage().submitted,
        ONE_FRAME
    );
    assert_eq!(relay.connection_usage().senders, 1);
    assert_eq!(relay.connection_usage().receivers, 1);
    assert!(relay.generations.connection(&connection(99)).is_none());
    assert_eq!(relay.connection_usage().controls, 0);
    let _ = relay.handle(Input::Closed(connection(99)), fixture.at);
    assert_eq!(relay.connection_usage().controls, 0);
}

#[test]
fn full_receiver_capacity_still_allows_live_sender_resume() {
    let fixture = Fixture::new();
    let mut relay = bounded(&fixture, 2, 1, 2);
    fixture.register(&mut relay);
    let (_, flows) = fixture.join(&mut relay, 2);
    assert_eq!(relay.connection_usage().senders, 1);
    assert_eq!(relay.connection_usage().receivers, 1);
    assert_receiver_capacity_refused(&fixture, &mut relay, connection(4), fixture.at);
    // The sender can overlap a replacement socket even while the receiver pool is full.
    let at = fixture.begin_resume(&mut relay, 3);
    assert_eq!(relay.connection_usage().senders, 2);
    let ownership = work(&fixture.control(&mut relay, connection(3), "resumeProofB64", at));
    let completed = complete(&mut relay, &ownership, at);
    assert!(completed.outputs.iter().any(|output| matches!(
        output,
        Output::Close(target) if *target == connection(1)
    )));
    for flow in flows {
        let _ = relay.handle(Input::Discarded(flow), at);
    }
    let _ = relay.handle(Input::Closed(connection(1)), at);
    assert_eq!(relay.connection_usage().senders, 1);
}

#[test]
fn unauthenticated_sender_frames_cannot_starve_live_sender_resume() {
    use sha2::{Digest, Sha256};

    let fixture = Fixture::new();
    let mut relay = bounded(&fixture, 2, 1, 4);
    fixture.register(&mut relay);
    assert_eq!(relay.connection_usage().senders, 1);

    // 1) A stalled 1-frame RESUME_INIT stays in the control pool and never occupies
    //    the sole spare sender slot during its 5s credential timeout.
    let stalled = connection(10);
    assert_eq!(
        relay.handle(Input::Connected(stalled), fixture.at).refusal,
        None
    );
    let wait = fixture.control(&mut relay, stalled, "resumeInitB64", fixture.at);
    assert_eq!(wait.refusal, None);
    assert_eq!(relay.connection_usage().senders, 1);
    assert_eq!(relay.connection_usage().controls, 1);

    // 2) A forged 2-frame RESUME whose self-consistent token does not match the
    //    incumbent registration is refused before entering the sender pool.
    let forged = connection(11);
    assert_eq!(
        relay.handle(Input::Connected(forged), fixture.at).refusal,
        None
    );
    let mut forged_cred = fixture.frame("resumeCredentialB64");
    forged_cred[8] ^= 0xff;
    let forged_hash = Sha256::digest(&forged_cred[8..40]);
    let mut forged_init = fixture.frame("resumeInitB64");
    forged_init[84..116].copy_from_slice(&forged_hash);
    assert_eq!(
        relay
            .handle(
                Input::Control {
                    connection: forged,
                    frame: &forged_init,
                },
                fixture.at,
            )
            .refusal,
        None
    );
    let refused = relay.handle(
        Input::Control {
            connection: forged,
            frame: &forged_cred,
        },
        fixture.at,
    );
    assert!(refused.outputs.iter().any(|output| matches!(
        output,
        Output::Send {
            connection: target,
            control: Control::Error(crate::error_frame::ErrorFrame::InvalidProof),
        } if *target == forged
    )));
    assert_eq!(relay.connection_usage().senders, 1);
    let _ = relay.handle(Input::Disconnected(forged), fixture.at);
    let _ = relay.handle(Input::Closed(forged), fixture.at);

    // 3) A duplicate fresh REGISTER against the published share also never takes
    //    a sender slot.
    let duplicate = connection(12);
    assert_eq!(
        relay
            .handle(Input::Connected(duplicate), fixture.at)
            .refusal,
        None
    );
    let _ = fixture.control(&mut relay, duplicate, "registerInitB64", fixture.at);
    assert_eq!(relay.connection_usage().senders, 1);
    let _ = relay.handle(Input::Disconnected(duplicate), fixture.at);
    let _ = relay.handle(Input::Closed(duplicate), fixture.at);

    // The legitimate sender's RESUME still succeeds while `stalled` sits idle.
    let at = fixture.begin_resume(&mut relay, 3);
    assert_eq!(relay.connection_usage().senders, 2);
    let ownership = work(&fixture.control(&mut relay, connection(3), "resumeProofB64", at));
    let completed = complete(&mut relay, &ownership, at);
    assert!(completed.outputs.iter().any(|output| matches!(
        output,
        Output::Close(target) if *target == connection(1)
    )));
    let _ = relay.handle(Input::Closed(connection(1)), at);
    let _ = relay.handle(Input::Disconnected(stalled), at);
    let _ = relay.handle(Input::Closed(stalled), at);
    assert_eq!(relay.connection_usage().senders, 1);
    assert_eq!(relay.connection_usage().controls, 0);
}

#[test]
fn detached_sender_blocking_vacant_fresh_register_cancels_reservation() {
    let fixture = Fixture::new();
    let mut relay = bounded(&fixture, 1, 1, 2);
    fixture.register(&mut relay);
    // Detach the owner and let grace lapse into Vacant while physical release
    // is still pending on connection(1), leaving senders = 1 / 1.
    let grace_step = relay.handle(Input::Disconnected(connection(1)), fixture.at);
    let grace_work = work(&grace_step);
    let grace_done = complete(&mut relay, &grace_work, fixture.at);
    let lapsed_at = grace_done.deadline.unwrap();
    let lapse_work = work(&relay.handle(Input::Tick, lapsed_at));
    let _ = complete(&mut relay, &lapse_work, lapsed_at);
    assert_eq!(relay.lifecycle.phase(), Phase::Vacant);
    assert_eq!(relay.connection_usage().senders, 1);

    let candidate = connection(2);
    assert_eq!(
        relay.handle(Input::Connected(candidate), lapsed_at).refusal,
        None
    );
    let refused = fixture.control(&mut relay, candidate, "registerInitB64", lapsed_at);
    assert_eq!(refused.refusal, Some(Error::Capacity));
    assert!(refused.outputs.iter().any(|output| matches!(
        output,
        Output::Send {
            connection: target,
            control: Control::Error(crate::error_frame::ErrorFrame::Admission(retry)),
        } if *target == candidate && *retry == ADMISSION_RETRY
    )));
    assert_eq!(relay.lifecycle.phase(), Phase::Vacant);
    let _ = relay.handle(Input::Closed(candidate), lapsed_at);
    let _ = relay.handle(Input::Closed(connection(1)), lapsed_at);
    assert_eq!(relay.connection_usage().senders, 0);
}

#[cfg(feature = "hibernation")]
#[test]
fn hibernation_preserves_stop_capacity_beside_saturated_receivers() {
    let fixture = Fixture::new();
    let mut relay = bounded(&fixture, 2, 1, 1);
    let stored = fixture.register(&mut relay);
    let (session, flows) = fixture.join(&mut relay, 2);
    submit_frames(&mut relay, session, flows[0], 1, fixture.at);
    let snapshots = snapshot_all(&relay);
    let (mut restored, _) = Relay::restore_hibernated(
        fixture.identity(2),
        relay.limits,
        &Hibernated {
            record: Some(stored),
            last_session: relay.last_session(),
            surviving: &[session.sender(), session.receiver()],
            connections: &snapshots,
        },
        Trace::default(),
        fixture.at,
    )
    .unwrap();
    assert_eq!(restored.connection_usage().senders, 1);
    assert_eq!(restored.connection_usage().receivers, 1);
    assert_eq!(restored.connection_usage().controls, 0);
    assert_receiver_capacity_refused(&fixture, &mut restored, connection(10), fixture.at);
    fixture.prepare_stop(&mut restored);
    assert_eq!(restored.connection_usage().controls, 1);
    let stop = fixture.stop(&mut restored);
    assert!(finish_stop(&mut restored, stop, fixture.at));
    assert_eq!(
        ledger_of(&restored, session.sender()).usage().submitted,
        ONE_FRAME
    );
}

#[test]
fn reserved_control_capacity_still_requires_a_valid_sender_proof() {
    let fixture = Fixture::new();
    let mut relay = bounded(&fixture, 1, 1, 1);
    fixture.register(&mut relay);
    fixture.prepare_stop(&mut relay);
    let mut invalid = fixture.frame("stopProofB64");
    *invalid.last_mut().unwrap() ^= 1;
    let refused = relay.handle(
        Input::Control {
            connection: connection(99),
            frame: &invalid,
        },
        fixture.at,
    );
    assert!(
        !refused
            .outputs
            .iter()
            .any(|output| matches!(output, Output::Work(_)))
    );
    assert_eq!(relay.lifecycle.phase(), Phase::Published);
    assert_eq!(relay.connection_usage().senders, 1);
    assert_eq!(relay.connection_usage().receivers, 0);
    let _ = relay.handle(Input::Closed(connection(99)), fixture.at);
    fixture.prepare_stop_on(&mut relay, connection(100));
    let stop = fixture.control(&mut relay, connection(100), "stopProofB64", fixture.at);
    assert!(finish_stop(&mut relay, stop, fixture.at));
}

#[test]
fn control_concurrency_and_attempt_rate_remain_bounded() {
    let fixture = Fixture::new();
    let mut limits = Fixture::limits();
    limits.handshakes = HandshakeLimits {
        concurrent: 1,
        attempts: AttemptRate {
            burst: 2,
            refill: Duration::from_millis(100),
        },
    };
    let (mut relay, _) = Relay::restore(
        fixture.identity(1),
        limits,
        None,
        Trace::default(),
        fixture.at,
    )
    .unwrap();
    assert_eq!(
        relay
            .handle(Input::Connected(connection(1)), fixture.at)
            .refusal,
        None
    );
    let duplicate = relay.handle(Input::Connected(connection(1)), fixture.at);
    assert_eq!(duplicate.refusal, Some(Error::UnknownConnection));
    assert!(duplicate.outputs.is_empty());

    let refused = relay.handle(Input::Connected(connection(2)), fixture.at);
    assert_eq!(refused.refusal, Some(Error::Capacity));
    assert!(matches!(
        refused.outputs.as_slice(),
        [
            Output::Send {
                connection: target,
                control: Control::Error(crate::error_frame::ErrorFrame::Admission(retry)),
            },
            Output::Close(closed),
        ] if *target == connection(2) && closed == target && *retry == ADMISSION_RETRY
    ));
    let _ = relay.handle(Input::Closed(connection(1)), fixture.at);
    assert_eq!(
        relay
            .handle(Input::Connected(connection(2)), fixture.at)
            .refusal,
        None
    );
    let _ = relay.handle(Input::Closed(connection(2)), fixture.at);
    let throttled = relay.handle(
        Input::Connected(connection(3)),
        UnixMillis(fixture.at.0 + 99),
    );
    assert_eq!(throttled.refusal, Some(Error::HandshakeRate));
    assert!(matches!(
        throttled.outputs.as_slice(),
        [Output::Close(target)] if *target == connection(3)
    ));
    assert_eq!(
        relay
            .handle(
                Input::Connected(connection(4)),
                UnixMillis(fixture.at.0 + 100)
            )
            .refusal,
        None
    );
    assert_eq!(relay.connection_usage().senders, 0);
    assert_eq!(relay.connection_usage().receivers, 0);
}

#[test]
fn pending_stop_storage_cannot_hold_a_control_socket_indefinitely() {
    let fixture = Fixture::new();
    let mut relay = bounded(&fixture, 1, 1, 1);
    fixture.register(&mut relay);
    fixture.prepare_stop(&mut relay);
    let deadline = relay.generations.control_deadline(&connection(99)).unwrap();
    let initial = fixture.stop(&mut relay);
    let expired = relay.handle(Input::Tick, deadline);
    assert!(relay.observer().0.iter().any(|obs| matches!(
        obs,
        Observation::Relay {
            connection: Some(target),
            decision: RelayDecision::ControlExpired,
            ..
        } if *target == connection(99)
    )));
    assert!(
        expired
            .outputs
            .iter()
            .any(|output| matches!(output, Output::Close(target) if *target == connection(99)))
    );
    let _ = relay.handle(Input::Disconnected(connection(99)), deadline);
    assert_eq!(relay.connection_usage().controls, 0);
    assert!(!finish_stop(&mut relay, initial, deadline));
    assert_eq!(relay.lifecycle.phase(), Phase::Stopped);
    assert_eq!(
        relay
            .handle(Input::Connected(connection(100)), deadline)
            .refusal,
        None
    );
}

#[test]
fn rate_refill_is_bounded_and_backward_time_never_refunds_attempts() {
    let mut rate = AttemptLimiter::new(
        AttemptRate {
            burst: 2,
            refill: Duration::from_millis(100),
        },
        UnixMillis(100),
    )
    .unwrap();
    assert!(rate.attempt(UnixMillis(100)));
    assert!(rate.attempt(UnixMillis(100)));
    assert!(!rate.attempt(UnixMillis(0)));
    assert!(!rate.attempt(UnixMillis(199)));
    assert!(rate.attempt(UnixMillis(200)));
    assert!(!rate.attempt(UnixMillis(200)));
    assert!(rate.attempt(UnixMillis(u64::MAX)));
    assert!(rate.attempt(UnixMillis(u64::MAX)));
    assert!(!rate.attempt(UnixMillis(u64::MAX)));
    for attempts in [
        AttemptRate {
            burst: 0,
            refill: CONTROL_LIFETIME,
        },
        AttemptRate {
            burst: 1,
            refill: Duration::ZERO,
        },
        AttemptRate {
            burst: 1,
            refill: Duration::MAX,
        },
    ] {
        assert!(AttemptLimiter::new(attempts, UnixMillis(0)).is_err());
    }
}

#[test]
fn attempt_reserve_protects_burst_headroom_and_refills() {
    let mut rate = AttemptLimiter::new(
        AttemptRate {
            burst: 4,
            refill: Duration::from_millis(100),
        },
        UnixMillis(100),
    )
    .unwrap();
    assert_eq!(rate.burst(), 4);
    assert!(!rate.attempt_with_reserve(UnixMillis(100), 4));
    assert!(!rate.attempt_with_reserve(UnixMillis(100), u32::MAX));
    assert!(rate.attempt_with_reserve(UnixMillis(100), 2));
    assert!(rate.attempt_with_reserve(UnixMillis(100), 2));
    assert!(!rate.attempt_with_reserve(UnixMillis(100), 2));
    assert!(rate.attempt_with_reserve(UnixMillis(100), 1));
    assert!(!rate.attempt_with_reserve(UnixMillis(100), 1));
    assert!(rate.attempt_with_reserve(UnixMillis(100), 0));
    assert!(!rate.attempt_with_reserve(UnixMillis(100), 0));
    // One refill stays exclusively available to reserve=0 callers even if lower
    // priority callers probe first.
    assert!(!rate.attempt_with_reserve(UnixMillis(200), 2));
    assert!(!rate.attempt_with_reserve(UnixMillis(200), 1));
    assert!(rate.attempt_with_reserve(UnixMillis(200), 0));
    // Backwards time cannot replenish reserved tokens.
    assert!(!rate.attempt_with_reserve(UnixMillis(50), 0));
}

// Distinct from ADMISSION_RETRY (250ms) so tests prove HostRoleGate forwards host hints.
const DENY_RETRY: crate::error_frame::RetryAfter =
    match crate::error_frame::RetryAfter::from_millis(500) {
        Some(value) => value,
        None => unreachable!(),
    };

struct DenyGate(usize);

impl RoleGate for DenyGate {
    fn admit(&mut self, _connection: ConnectionRef, _request: RoleRequest<'_>) -> RoleDecision {
        self.0 += 1;
        RoleDecision::Refuse(DENY_RETRY)
    }
}

#[test]
fn absent_resume_probe_stays_in_control_and_bypasses_role_gate() {
    let fixture = Fixture::new();
    let mut relay = bounded(&fixture, 1, 1, 2);
    let mut gate = DenyGate(0);
    let probe = connection(10);
    let at = UnixMillis(
        unix_seconds(fixture.text("resumeExpiresAt")).start().0 - REGISTRATION_BUDGET - 1,
    );
    assert_eq!(relay.handle(Input::Connected(probe), at).refusal, None);
    let init = fixture.frame("resumeInitB64");
    let cred = fixture.frame("resumeCredentialB64");
    assert_eq!(
        relay
            .handle_with(
                Input::Control {
                    connection: probe,
                    frame: &init,
                },
                at,
                &mut gate,
            )
            .refusal,
        None
    );
    let step = relay.handle_with(
        Input::Control {
            connection: probe,
            frame: &cred,
        },
        at,
        &mut gate,
    );
    assert_eq!(step.refusal, None);
    assert_eq!(gate.0, 0);
    assert_eq!(relay.connection_usage().senders, 0);
    assert_eq!(relay.connection_usage().controls, 1);
    let request = challenge(&step);
    let seed = challenge_seed(
        fixture.text("resumeChallengeIdB64"),
        fixture.text("resumeChallengeNonceB64"),
    );
    let _ = relay.handle(Input::Challenge { request, seed }, at);
    let proof = fixture.frame("resumeProofB64");
    let not_found = relay.handle_with(
        Input::Control {
            connection: probe,
            frame: &proof,
        },
        at,
        &mut gate,
    );
    assert!(not_found.outputs.iter().any(|output| matches!(
        output,
        Output::Send {
            connection: target,
            control: Control::Error(crate::error_frame::ErrorFrame::NotFound),
        } if *target == probe
    )));
    assert_eq!(gate.0, 0);
}

#[test]
fn vacant_join_bypasses_role_gate_and_host_refusal_cancels_fresh_reservation() {
    let fixture = Fixture::new();
    let mut relay = bounded(&fixture, 1, 1, 2);
    let mut gate = DenyGate(0);

    // JOIN on a vacant share returns NotFound without consulting RoleGate.
    let joiner = connection(11);
    assert_eq!(
        relay.handle(Input::Connected(joiner), fixture.at).refusal,
        None
    );
    let join = fixture.frame("joinB64");
    let join_step = relay.handle_with(
        Input::Control {
            connection: joiner,
            frame: &join,
        },
        fixture.at,
        &mut gate,
    );
    assert!(join_step.outputs.iter().any(|output| matches!(
        output,
        Output::Send {
            connection: target,
            control: Control::Error(crate::error_frame::ErrorFrame::NotFound),
        } if *target == joiner
    )));
    assert_eq!(gate.0, 0);
    assert!(relay.observer().0.iter().any(|item| matches!(item,
        Observation::Lifecycle(value)
            if value.event == crate::lifecycle::ObservedEvent::CheckJoin
                && value.decision == crate::lifecycle::Decision::Refused(crate::lifecycle::Refusal::NotFound)
                && value.connection == Some(joiner)
    )));
    let _ = relay.handle(Input::Closed(joiner), fixture.at);

    // Host RoleGate refusal on a valid fresh REGISTER cancels the lifecycle
    // reservation, forwards the host retry hint, and leaves senders = 0.
    let fresh = connection(12);
    assert_eq!(
        relay.handle(Input::Connected(fresh), fixture.at).refusal,
        None
    );
    let reg_init = fixture.frame("registerInitB64");
    let request = crate::access::RegistrationRequest::from_frame(fresh, &reg_init).unwrap();
    assert_eq!(
        relay
            .handle(Input::Authorizing(&request), fixture.at)
            .refusal,
        None
    );
    let auth = request.resolve(
        crate::access::RegistrationDecision::Granted(crate::access::Attribution::Anonymous),
        fixture.at,
    );
    let refused = relay.handle_with(Input::Register(auth), fixture.at, &mut gate);
    assert_eq!(gate.0, 1);
    assert_eq!(refused.refusal, Some(Error::Capacity));
    assert!(refused.outputs.iter().any(|output| matches!(
        output,
        Output::Send {
            connection: target,
            control: Control::Error(crate::error_frame::ErrorFrame::Admission(retry)),
        } if *target == fresh && *retry == DENY_RETRY
    )));
    assert!(relay.observer().0.iter().any(|obs| matches!(
        obs,
        Observation::Relay {
            connection: Some(target),
            decision: decision @ RelayDecision::HostRoleCapacity {
                role: crate::handshake::ConnectionRole::Sender,
                retry_after: DENY_RETRY,
            },
            ..
        } if *target == fresh && decision.is_admission_refusal()
    )));
    assert!(!relay.observer().0.iter().any(|obs| matches!(
        obs,
        Observation::Relay {
            connection: Some(target),
            decision: RelayDecision::RoleCapacity { .. },
            ..
        } if *target == fresh
    )));
    assert_eq!(relay.lifecycle.phase(), Phase::Vacant);
    assert_eq!(relay.connection_usage().senders, 0);
}

#[test]
fn full_sessions_and_saturated_owner_flows_refuse_join_before_role_gate() {
    let fixture = Fixture::new();

    // 1) Exhausting per-share live sessions refuses before RoleGate with SessionCapacity.
    let mut limits = Fixture::limits();
    limits.receivers = 2;
    limits.sessions = 1;
    let (mut relay, _) = Relay::restore(
        fixture.identity(1),
        limits,
        None,
        Trace::default(),
        fixture.at,
    )
    .unwrap();
    fixture.register(&mut relay);
    let _ = fixture.join(&mut relay, 2);

    let mut gate = DenyGate(0);
    let candidate = connection(3);
    assert_eq!(
        relay
            .handle(Input::Connected(candidate), fixture.at)
            .refusal,
        None
    );
    let join = fixture.frame("joinB64");
    let refused = relay.handle_with(
        Input::Control {
            connection: candidate,
            frame: &join,
        },
        fixture.at,
        &mut gate,
    );
    assert_eq!(gate.0, 0);
    assert_eq!(refused.refusal, Some(Error::Capacity));
    assert_eq!(relay.connection_usage().receivers, 1);
    assert!(refused.outputs.iter().any(|output| matches!(
        output,
        Output::Send {
            connection: target,
            control: Control::Error(crate::error_frame::ErrorFrame::Admission(retry)),
        } if *target == candidate && *retry == ADMISSION_RETRY
    )));
    assert!(relay.observer().0.iter().any(|obs| matches!(
        obs,
        Observation::Relay {
            connection: Some(target),
            decision: RelayDecision::SessionCapacity { active: 1, limit: 1 },
            ..
        } if *target == candidate
    )));
    assert!(!relay.observer().0.iter().any(|obs| matches!(
        obs,
        Observation::Relay {
            connection: Some(target),
            decision: RelayDecision::RoleCapacity { .. } | RelayDecision::HostRoleCapacity { .. },
            ..
        } if *target == candidate
    )));
    let _ = relay.handle(Input::Closed(candidate), fixture.at);

    // 2) Settling flows filling the owner's retained_flows_per_connection refuse before
    //    RoleGate with OwnerFlowCapacity even when receiver and session pools have room.
    let mut flow_limits = Fixture::limits();
    flow_limits.receivers = 2;
    flow_limits.sessions = 4;
    flow_limits.retained_flows_per_connection = 1;
    let (mut churn_relay, _) = Relay::restore(
        fixture.identity(2),
        flow_limits,
        None,
        Trace::default(),
        fixture.at,
    )
    .unwrap();
    fixture.register(&mut churn_relay);
    let (first_session, _) = fixture.join(&mut churn_relay, 2);
    let receipt = receive(&mut churn_relay, first_session, fixture.at);
    assert_eq!(
        churn_relay
            .submit(&receipt, fixture.at, |_| Submission::Complete)
            .refusal,
        None
    );
    let dropped = churn_relay.handle(Input::Disconnected(connection(2)), fixture.at);
    for output in dropped.outputs {
        if let Output::Discard(flow) = output {
            let _ = churn_relay.handle(Input::Discarded(flow), fixture.at);
        }
    }
    let _ = churn_relay.handle(Input::Closed(connection(2)), fixture.at);
    assert_eq!(churn_relay.connection_usage().receivers, 0);

    let mut churn_gate = DenyGate(0);
    let newcomer = connection(4);
    assert_eq!(
        churn_relay
            .handle(Input::Connected(newcomer), fixture.at)
            .refusal,
        None
    );
    let refused = churn_relay.handle_with(
        Input::Control {
            connection: newcomer,
            frame: &join,
        },
        fixture.at,
        &mut churn_gate,
    );
    assert_eq!(churn_gate.0, 0);
    assert_eq!(refused.refusal, Some(Error::Capacity));
    assert_eq!(churn_relay.connection_usage().receivers, 0);
    assert!(refused.outputs.iter().any(|output| matches!(
        output,
        Output::Send {
            connection: target,
            control: Control::Error(crate::error_frame::ErrorFrame::Admission(retry)),
        } if *target == newcomer && *retry == ADMISSION_RETRY
    )));
    assert!(churn_relay.observer().0.iter().any(|obs| matches!(
        obs,
        Observation::Relay {
            connection: Some(target),
            decision: RelayDecision::OwnerFlowCapacity {
                owner,
                refusal: crate::flow::Refusal::FlowCapacity,
            },
            ..
        } if *target == newcomer && *owner == connection(1)
    )));
}

#[test]
fn host_role_gate_refusal_on_join_emits_host_role_capacity_not_per_share_role_capacity() {
    let fixture = Fixture::new();
    let mut relay = bounded(&fixture, 2, 2, 2);
    fixture.register(&mut relay);

    let mut gate = DenyGate(0);
    let joiner = connection(2);
    assert_eq!(
        relay.handle(Input::Connected(joiner), fixture.at).refusal,
        None
    );
    let join = fixture.frame("joinB64");
    let refused = relay.handle_with(
        Input::Control {
            connection: joiner,
            frame: &join,
        },
        fixture.at,
        &mut gate,
    );
    assert_eq!(gate.0, 1);
    assert_eq!(refused.refusal, Some(Error::Capacity));
    assert_eq!(relay.connection_usage().receivers, 0);
    assert!(refused.outputs.iter().any(|output| matches!(
        output,
        Output::Send {
            connection: target,
            control: Control::Error(crate::error_frame::ErrorFrame::Admission(retry)),
        } if *target == joiner && *retry == DENY_RETRY
    )));
    assert!(relay.observer().0.iter().any(|obs| matches!(
        obs,
        Observation::Relay {
            connection: Some(target),
            decision: decision @ RelayDecision::HostRoleCapacity {
                role: crate::handshake::ConnectionRole::Receiver,
                retry_after: DENY_RETRY,
            },
            ..
        } if *target == joiner && decision.is_admission_refusal()
    )));
    assert!(!relay.observer().0.iter().any(|obs| matches!(
        obs,
        Observation::Relay {
            connection: Some(target),
            decision: RelayDecision::RoleCapacity { .. },
            ..
        } if *target == joiner
    )));
    assert!(!RelayDecision::Connected.is_admission_refusal());
    assert!(
        !RelayDecision::RoleAdmitted(crate::handshake::ConnectionRole::Receiver)
            .is_admission_refusal()
    );
}

#[test]
fn non_capacity_role_preparation_error_does_not_emit_admission_frame() {
    let fixture = Fixture::new();
    let mut relay = bounded(&fixture, 1, 1, 2);
    let mut step = RelayStep::default();
    let mut gate = DenyGate(0);
    let result = relay.admit_role(
        connection(77),
        RoleRequest::Receiver,
        fixture.at,
        &mut step,
        &mut gate,
    );
    assert_eq!(result, Err(Error::UnknownConnection));
    assert_eq!(gate.0, 0);
    assert!(step.outputs.is_empty());
}

#[test]
fn expired_and_refused_control_sockets_free_slots_before_disconnect_returns() {
    let fixture = Fixture::new();
    let mut relay = bounded(&fixture, 1, 1, 1);
    let first = relay.handle(Input::Connected(connection(1)), fixture.at);
    assert_eq!(first.refusal, None);
    let deadline = first.deadline.unwrap();

    // While the first waiter is still within its first-frame budget, a second socket is refused.
    let refused = relay.handle(Input::Connected(connection(2)), UnixMillis(deadline.0 - 1));
    assert_eq!(refused.refusal, Some(Error::Capacity));
    assert_eq!(relay.connection_usage().controls, 1);

    // At expiry, closing the timed-out control socket retires its slot in the
    // same step so the newcomer is admitted without waiting for Input::Disconnected.
    let admitted = relay.handle(Input::Connected(connection(3)), deadline);
    assert_eq!(admitted.refusal, None);
    assert!(admitted.outputs.iter().any(|output| matches!(
        output,
        Output::Close(target) if *target == connection(1)
    )));
    assert!(relay.generations.connection(&connection(1)).is_none());
    assert_eq!(relay.connection_usage().controls, 1);

    // A refused JOIN on a vacant share also releases its control slot on close.
    let join = fixture.control(&mut relay, connection(3), "joinB64", deadline);
    assert!(join.outputs.iter().any(|output| matches!(
        output,
        Output::Send {
            connection: target,
            control: Control::Error(crate::error_frame::ErrorFrame::NotFound),
        } if *target == connection(3)
    )));
    assert!(join.outputs.iter().any(|output| matches!(
        output,
        Output::Close(target) if *target == connection(3)
    )));
    assert_eq!(relay.connection_usage().controls, 0);
    assert_eq!(
        relay
            .handle(Input::Connected(connection(4)), deadline)
            .refusal,
        None
    );
    // Late disconnect/close callbacks from already-retired control sockets stay idempotent.
    let _ = relay.handle(Input::Disconnected(connection(1)), deadline);
    let _ = relay.handle(Input::Closed(connection(3)), deadline);
    assert_eq!(relay.connection_usage().controls, 1);
}
