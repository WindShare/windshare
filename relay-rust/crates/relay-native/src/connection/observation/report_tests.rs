use super::*;
use crate::connection::observation::Operation;
use crate::test_support::{capture_events, connection};
use windshare_relay_core::{
    error_frame::ErrorFrame,
    sessions::{EndReason, RetirementReason},
};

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
async fn receiver_exits_and_receiver_incidents_cannot_hide_sender_loss() {
    let metrics = Metrics::default();
    let events = capture_events(|| {
        drop(read_failure(&metrics, 1, receiver(), Fault::MissingClose));
        for id in [2, 3] {
            drop(read_failure(&metrics, id, receiver(), Fault::TimedOut));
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
fn receiver_departures_keep_raw_errors_and_leave_the_write_sample_available() {
    use tokio_tungstenite::tungstenite::{Error, error::ProtocolError};
    let metrics = Metrics::default();
    let after_close = Fault::from(&Error::Protocol(ProtocolError::SendAfterClosing));
    assert_eq!(after_close, Fault::SendAfterClose);
    let events = capture_events(|| {
        for fault in [Fault::Closed, Fault::Reset, after_close] {
            let mut report = Report::upgraded(connection(1), metrics.clone());
            report.closing(Trigger::PeerClose, Closure::Drain);
            report.peer_close = PeerClose::Code(CloseCode::Normal);
            report.protocol = Some(receiver());
            report.write_error = Some(fault);
            report.cleanup = Cleanup::Completed;
        }
        for fault in [Fault::MissingClose, Fault::Reset, Fault::Aborted] {
            let mut report = read_failure(&metrics, 2, receiver(), fault);
            report.write_error = Some(Fault::Closed);
        }
        let mut failed = read_failure(&metrics, 3, receiver(), Fault::Reset);
        failed.write_error = Some(Fault::BrokenPipe);
    });
    assert_eq!(events.len(), 1);
    assert_eq!(events[0]["fields"]["connection_id"], 3);
    assert_eq!(events[0]["fields"]["incident"], "Write");
    assert_eq!(metrics.lifecycle().read_errors.get(), 4);
    assert_eq!(metrics.lifecycle().write_errors.get(), 7);
    assert_eq!(metrics.lifecycle().suppressed.get(), 0);
}

#[test]
fn close_reply_cannot_excuse_an_earlier_write_failure_or_an_unrelated_fault() {
    let mut report = Report::upgraded(connection(1), Metrics::default());
    report.protocol = Some(receiver());
    report.closing(Trigger::WriteError, Closure::Abort);
    report.write_error = Some(Fault::Reset);
    report.peer_close = PeerClose::Code(CloseCode::Normal);
    assert_eq!(report.incident(), Some(Incident::Write));
    report.closing(Trigger::PeerClose, Closure::Drain);
    for fault in [Fault::Protocol, Fault::TimedOut, Fault::Io] {
        report.write_error = Some(fault);
        assert_eq!(report.incident(), Some(Incident::Write));
    }
    report.write_error = None;
    report.peer_close = PeerClose::Code(CloseCode::Error);
    assert_eq!(report.incident(), Some(Incident::ReceiverLoss));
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
fn absent_stop_does_not_consume_the_sample_for_an_interrupted_registration() {
    let metrics = Metrics::default();
    let events = capture_events(|| {
        let absent = Protocol {
            operation: Some(Operation::Stop),
            decision: Decision::Refused(ErrorFrame::NotFound),
            ..Protocol::default()
        };
        let mut report = read_failure(&metrics, 1, absent, Fault::Reset);
        report.closing(Trigger::Local, Closure::Drain);
        assert_eq!(report.incident(), Some(Incident::Read));
        report.writer_drained = true;
        assert_eq!(report.incident(), None);
        report.protocol.as_mut().unwrap().operation = Some(Operation::Join);
        assert_eq!(report.incident(), Some(Incident::Read));
        report.protocol.as_mut().unwrap().operation = Some(Operation::Stop);
        drop(report);
        let pending = Protocol {
            operation: Some(Operation::Register),
            ..Protocol::default()
        };
        drop(read_failure(&metrics, 2, pending, Fault::MissingClose));
    });
    assert_eq!(events.len(), 1);
    assert_eq!(events[0]["fields"]["connection_id"], 2);
    assert_eq!(metrics.lifecycle().read_errors.get(), 2);
    assert_eq!(metrics.lifecycle().suppressed.get(), 0);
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
