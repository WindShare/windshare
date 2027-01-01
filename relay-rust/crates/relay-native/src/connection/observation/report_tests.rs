use super::*;
use crate::connection::observation::Operation;
use crate::test_support::{capture_events, connection};

fn read_failure(metrics: &Metrics, id: u64, protocol: Protocol, fault: Fault) -> Report {
    let mut report = Report::upgraded(connection(id), metrics.clone());
    report.closing(Trigger::ReadError, Closure::Abort);
    report.protocol = Some(protocol);
    report.read_error = Some(fault);
    report.cleanup = Cleanup::Completed;
    report
}

fn receiver() -> Protocol {
    Protocol {
        operation: Some(Operation::Join),
        role: Some(ConnectionRole::Receiver),
        decision: Decision::Active,
        retirement: Some(RetirementReason::Ended(EndReason::ReceiverDisconnected)),
        active_disconnected: 1,
        ..Protocol::default()
    }
}

#[tokio::test(start_paused = true)]
async fn receiver_eof_and_receiver_incidents_cannot_hide_sender_loss() {
    let metrics = Metrics::default();
    let events = capture_events(|| {
        drop(read_failure(&metrics, 1, receiver(), Fault::MissingClose));
        for id in [2, 3] {
            drop(read_failure(&metrics, id, receiver(), Fault::Reset));
        }
        let sender = Protocol {
            operation: Some(Operation::Register),
            role: Some(ConnectionRole::Sender),
            decision: Decision::Registered,
            active_disconnected: 2,
            ..Protocol::default()
        };
        drop(read_failure(&metrics, 4, sender, Fault::MissingClose));
    });
    assert_eq!(events.len(), 2);
    assert_eq!(events[0]["fields"]["connection_id"], 2);
    assert_eq!(events[1]["fields"]["connection_id"], 4);
    assert_eq!(events[1]["fields"]["active_sessions_disconnected"], 2);
    assert_eq!(metrics.lifecycle().read_errors.get(), 4);
    assert_eq!(metrics.lifecycle().suppressed.get(), 1);
}

#[test]
fn probes_and_drained_stop_replies_keep_transport_evidence_without_warning() {
    let metrics = Metrics::default();
    let events = capture_events(|| {
        drop(read_failure(
            &metrics,
            1,
            Protocol::default(),
            Fault::MissingClose,
        ));
        let stopped = Protocol {
            operation: Some(Operation::Stop),
            decision: Decision::Stopped,
            ..Protocol::default()
        };
        let mut report = read_failure(&metrics, 2, stopped, Fault::Reset);
        report.closing(Trigger::Local, Closure::Drain);
        assert_eq!(report.incident(), Some(Incident::Read));
        report.writer_drained = true;
        drop(report);
    });
    assert!(events.is_empty(), "unexpected warning: {events:?}");
    assert_eq!(metrics.lifecycle().suppressed.get(), 0);
    assert_eq!(metrics.lifecycle().read_errors.get(), 2);
    assert_eq!(metrics.lifecycle().ended.get(), 2);
}

#[test]
fn missing_close_does_not_mask_failed_setup_write_timeout_or_silence() {
    let metrics = Metrics::default();
    let pending = Protocol {
        operation: Some(Operation::Resume),
        ..Protocol::default()
    };
    let report = read_failure(&metrics, 1, pending, Fault::MissingClose);
    assert_eq!(report.incident(), Some(Incident::Read));
    let mut report = read_failure(&metrics, 2, receiver(), Fault::MissingClose);
    report.write_error = Some(Fault::BrokenPipe);
    assert_eq!(report.incident(), Some(Incident::Write));
    report.write_error = None;
    report.cleanup = Cleanup::DeadlineExpired;
    assert_eq!(report.incident(), Some(Incident::Drain));
    report.cleanup = Cleanup::Completed;
    report.protocol.as_mut().unwrap().close = Some(ProtocolClose::Silent);
    assert_eq!(report.incident(), Some(Incident::Silent));
}
