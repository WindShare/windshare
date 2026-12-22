use super::*;
use crate::share::admission::FIRST_FRAME_GRACE;

fn open(relay: &mut Relay, id: u64, at: UnixMillis) -> RelayStep {
    let step = relay.handle(Input::Connected(connection(id)), at);
    assert_eq!(step.refusal, None);
    step
}

#[test]
fn full_burst_protects_young_sockets_then_recycles_only_the_oldest_for_join() {
    let f = Fixture::new();
    let mut relay = bounded(&f, 2, 2, 2);
    f.register(&mut relay);
    f.join(&mut relay, 2);
    let oldest = connection(9);
    let eligible = f.at.saturating_add(FIRST_FRAME_GRACE);
    let _ = open(&mut relay, 9, f.at);
    let _ = open(&mut relay, 3, UnixMillis(f.at.0 + 1));
    assert_eq!(
        relay
            .handle(Input::Connected(connection(4)), UnixMillis(eligible.0 - 1))
            .refusal,
        Some(Error::Capacity)
    );
    assert_eq!(
        relay.handle(Input::Connected(oldest), eligible).refusal,
        Some(Error::UnknownConnection)
    );
    let step = open(&mut relay, 5, eligible);
    assert!(matches!(step.outputs.as_slice(), [
        Output::Send { connection: target, control: Control::Error(ErrorFrame::Admission(retry)) },
        Output::Close(closed),
    ] if *target == oldest && *closed == oldest && *retry == ADMISSION_RETRY));
    assert!(relay.generations.control_deadline(&oldest).is_none());
    assert_eq!(relay.connection_usage().controls, 2);
    assert!(
        relay
            .observer()
            .0
            .iter()
            .any(|observation| matches!(observation,
                Observation::Relay {
                    connection: Some(previous),
                    decision: RelayDecision::SilentControlReplaced { replacement }, ..
                } if *previous == oldest && *replacement == connection(5)
            ))
    );
    // The original transport may report closure after its slot has been reused.
    let _ = relay.handle(Input::Closed(oldest), eligible);
    let joined = f.control(&mut relay, connection(5), "joinB64", eligible);
    assert_eq!(joined.refusal, None);
    assert_eq!(
        relay.connection_usage(),
        ConnectionUsage {
            senders: 1,
            receivers: 2,
            controls: 1
        }
    );
    assert!(relay.generations.contains(&connection(3)));
}

#[test]
fn free_capacity_leaves_the_full_first_frame_budget_for_slow_joiners() {
    let f = Fixture::new();
    let mut relay = bounded(&f, 2, 1, 2);
    f.register(&mut relay);
    let waiting = open(&mut relay, 7, f.at);
    let deadline = f.at.saturating_add(crate::handshake::FIRST_FRAME_TIMEOUT);
    assert_eq!(waiting.deadline, Some(deadline));
    let last_instant = UnixMillis(deadline.0 - 1);
    let later = open(&mut relay, 3, last_instant);
    assert!(later.outputs.is_empty());
    assert_eq!(later.deadline, Some(deadline));
    let joined = f.control(&mut relay, connection(7), "joinB64", last_instant);
    assert_eq!(joined.refusal, None);
    assert_eq!(relay.connection_usage().receivers, 1);
}

#[test]
fn rate_refusal_cannot_displace_an_eligible_waiter() {
    let f = Fixture::new();
    let mut limits = Fixture::limits();
    limits.handshakes = HandshakeLimits {
        concurrent: 1,
        attempts: AttemptRate {
            burst: 1,
            refill: CONTROL_LIFETIME,
        },
    };
    let (mut relay, _) =
        Relay::restore(f.identity(1), limits, None, Trace::default(), f.at).unwrap();
    let _ = open(&mut relay, 1, f.at);
    let eligible = f.at.saturating_add(FIRST_FRAME_GRACE);
    let refused = relay.handle(Input::Connected(connection(2)), eligible);
    assert_eq!(refused.refusal, Some(Error::HandshakeRate));
    assert!(relay.generations.contains(&connection(1)));
    assert!(!relay.generations.contains(&connection(2)));
    let registration = f.control(&mut relay, connection(1), "registerInitB64", eligible);
    assert_eq!(challenge(&registration).connection, connection(1));
}

#[test]
fn sender_can_resume_through_a_full_silent_pool() {
    let f = Fixture::new();
    let mut relay = bounded(&f, 2, 1, 1);
    f.register(&mut relay);
    let _ = open(&mut relay, 7, f.at);
    let at = f.begin_resume(&mut relay, 3);
    assert!(!relay.generations.contains(&connection(7)));
    let ownership = work(&f.control(&mut relay, connection(3), "resumeProofB64", at));
    let published = complete(&mut relay, &ownership, at);
    assert!(published.outputs.iter().any(|output| matches!(output,
        Output::Send { connection: sender, control: Control::Registered(_) } if *sender == connection(3)
    )));
}

#[test]
fn stop_challenge_survives_pressure_after_reclaiming_a_waiter() {
    let f = Fixture::new();
    let mut relay = bounded(&f, 2, 1, 1);
    f.register(&mut relay);
    let stop_at = UnixMillis(unix_seconds(f.text("stopExpiresAt")).start().0 - STOP_BUDGET - 1);
    let silent_at = UnixMillis(stop_at.0 - u64::try_from(FIRST_FRAME_GRACE.as_millis()).unwrap());
    let _ = open(&mut relay, 7, silent_at);
    f.prepare_stop(&mut relay);
    assert!(!relay.generations.contains(&connection(7)));
    assert_eq!(
        relay
            .handle(
                Input::Connected(connection(8)),
                stop_at.saturating_add(FIRST_FRAME_GRACE)
            )
            .refusal,
        Some(Error::Capacity)
    );
    let stop = f.stop(&mut relay);
    assert!(finish_stop(&mut relay, stop, f.at));
}
