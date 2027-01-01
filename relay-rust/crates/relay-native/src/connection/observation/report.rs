use super::{Decision, Fault, Protocol, ProtocolClose, counters::Incident};
use crate::{connection::Closure, node::Metrics};
use tokio::time::Instant;
use tokio_tungstenite::tungstenite::protocol::frame::coding::CloseCode;
use windshare_relay_core::{handshake::ConnectionRole, lifecycle::ConnectionRef};

#[derive(Clone, Copy, PartialEq, Eq, Debug)]
pub(in crate::connection) enum Trigger {
    SetupFailed,
    ActorUnavailable,
    Shutdown,
    GenerationRetired,
    Local,
    OutboxDropped,
    PeerClose,
    EndOfStream,
    InvalidFrame,
    ReadError,
    WriteError,
    WriterDrained,
    TaskFailed,
}

impl Trigger {
    fn source(self) -> &'static str {
        match self {
            Self::PeerClose | Self::InvalidFrame => "peer",
            Self::ReadError | Self::WriteError | Self::EndOfStream => "transport",
            _ => "local",
        }
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub(in crate::connection) enum Cleanup {
    Interrupted,
    Completed,
    DeadlineExpired,
    Shutdown,
    GenerationRetired,
}

enum End {
    BeforeTasks(Trigger),
    Running,
    Closing(Trigger, Closure),
}

#[derive(Debug, Default)]
pub(in crate::connection) enum PeerClose {
    #[default]
    Unseen,
    WithoutCode,
    Code(CloseCode),
}

/// One owner from HTTP upgrade through the actor's release receipt. Dropping
/// before supervision also accounts for attach failures and cancelled futures.
pub struct Report {
    pub connection: ConnectionRef,
    started: Instant,
    metrics: Metrics,
    end: End,
    pub(in crate::connection) peer_close: PeerClose,
    pub(in crate::connection) read_error: Option<Fault>,
    pub(in crate::connection) write_error: Option<Fault>,
    pub(in crate::connection) writer_drained: bool,
    pub(in crate::connection) cleanup: Cleanup,
    pub(in crate::connection) protocol: Option<Protocol>,
}

impl Report {
    pub fn upgraded(connection: ConnectionRef, metrics: Metrics) -> Self {
        Self {
            connection,
            started: Instant::now(),
            metrics,
            end: End::BeforeTasks(Trigger::SetupFailed),
            peer_close: PeerClose::Unseen,
            read_error: None,
            write_error: None,
            writer_drained: false,
            cleanup: Cleanup::Interrupted,
            protocol: None,
        }
    }

    pub(in crate::connection) fn before_tasks(&mut self, trigger: Trigger) {
        self.end = End::BeforeTasks(trigger);
    }

    pub(in crate::connection) fn running(&mut self) {
        self.end = End::Running;
    }

    pub(in crate::connection) fn closing(&mut self, trigger: Trigger, mode: Closure) {
        self.end = End::Closing(trigger, mode);
    }

    fn normal_peer_close(&self) -> bool {
        matches!(self.end, End::Closing(Trigger::PeerClose, _))
            && matches!(
                self.peer_close,
                PeerClose::WithoutCode | PeerClose::Code(CloseCode::Normal | CloseCode::Away)
            )
    }

    fn account(&self) {
        let totals = self.metrics.lifecycle();
        totals.ended.increment();
        if self.read_error.is_some() {
            totals.read_errors.increment();
        }
        if self.write_error.is_some() {
            totals.write_errors.increment();
        }
        if self.cleanup == Cleanup::DeadlineExpired {
            totals.drain_expired.increment();
        }
    }

    fn expected_disconnect(&self, info: &Protocol) -> bool {
        if info.close.is_some() {
            return false;
        }
        let read_disconnect = self.read_error.is_some_and(Fault::is_disconnect);
        if info.receiver_departed() {
            // The last credit or settlement can race a receiver leaving. Only a
            // peer-initiated normal Close explains a subsequent socket write fault.
            if self.normal_peer_close() {
                return self
                    .write_error
                    .is_none_or(|fault| fault == Fault::SendAfterClose || fault.is_disconnect());
            }
            // Cancelling a read can look like EOF, reset or abort depending on
            // the OS. Without a Close, retain independent write failures as WARN.
            return matches!(self.end, End::Closing(Trigger::ReadError, _))
                && read_disconnect
                && matches!(
                    self.write_error,
                    None | Some(Fault::Closed | Fault::SendAfterClose)
                );
        }
        // Upgrade probes and one-shot STOP clients deliberately skip the close
        // handshake. A failed or incomplete reply still needs investigation.
        read_disconnect
            && self.write_error.is_none()
            && info.role.is_none()
            && ((info.operation.is_none() && info.decision == Decision::Pending)
                || (info.completed_stop() && self.writer_drained))
    }

    fn incident(&self) -> Option<Incident> {
        match self.end {
            End::BeforeTasks(Trigger::SetupFailed | Trigger::ActorUnavailable)
            | End::Running
            | End::Closing(Trigger::TaskFailed | Trigger::ActorUnavailable, _) => {
                return Some(Incident::Internal);
            }
            End::BeforeTasks(_) => return None,
            End::Closing(..) => {}
        }
        let Some(info) = &self.protocol else {
            return Some(Incident::Internal);
        };
        let interrupted = info.active_disconnected != 0
            && !self.normal_peer_close()
            && !matches!(
                self.end,
                End::Closing(Trigger::Shutdown | Trigger::GenerationRetired, _)
            );
        if interrupted && info.role == Some(ConnectionRole::Sender) {
            return Some(Incident::SenderLoss);
        }
        if self.cleanup == Cleanup::DeadlineExpired {
            return Some(Incident::Drain);
        }
        if self.expected_disconnect(info) {
            return None;
        }
        if self.write_error.is_some() {
            return Some(Incident::Write);
        }
        if info.close == Some(ProtocolClose::Silent) {
            return Some(Incident::Silent);
        }
        if interrupted {
            return Some(Incident::ReceiverLoss);
        }
        self.read_error.map(|_| Incident::Read)
    }
}

impl Drop for Report {
    fn drop(&mut self) {
        self.account();
        let incident = self.incident();
        let warn = incident.is_some_and(|cause| self.metrics.lifecycle().permit(cause));
        if !warn && !tracing::enabled!(tracing::Level::DEBUG) {
            return;
        }
        let (trigger, mode) = match self.end {
            End::BeforeTasks(trigger) => (trigger, None),
            End::Running => (Trigger::TaskFailed, None),
            End::Closing(trigger, mode) => (trigger, Some(mode)),
        };
        let info = self.protocol.as_ref();
        let code = match self.peer_close {
            PeerClose::Code(code) => Some(u16::from(code)),
            _ => None,
        };
        // A close reply seen during drain must never replace the initial trigger.
        // A drained local writer is not evidence of peer application delivery.
        macro_rules! ended {
            ($level:expr) => {
                tracing::event!($level,
                    event = "connection_ended",
                    incident = incident.map(tracing::field::debug),
                    connection_id = self.connection.id.get(),
                    generation = self.connection.generation.get(),
                    duration_ms = self.started.elapsed().as_millis().try_into().unwrap_or(u64::MAX),
                    operation = info.and_then(Protocol::operation),
                    admitted_role = info.map(Protocol::role),
                    outcome = info.map(|p| p.decision.label()),
                    retirement = info.and_then(|p| p.retirement).map(tracing::field::debug),
                    active_sessions_disconnected = info.map(|p| p.active_disconnected),
                    protocol_close = info.and_then(|p| p.close).map(tracing::field::debug),
                    trigger_source = trigger.source(),
                    close_trigger = ?trigger,
                    close_mode = mode.map(tracing::field::debug),
                    peer_close_seen = !matches!(self.peer_close, PeerClose::Unseen),
                    peer_close_code = code,
                    writer_drained = self.writer_drained,
                    read_error = self.read_error.map(Fault::label),
                    write_error = self.write_error.map(Fault::label),
                    cleanup = mode.map(|_| tracing::field::debug(self.cleanup)),
                    release_confirmed = info.is_some(),
                )
            };
        }
        if warn {
            ended!(tracing::Level::WARN);
        } else {
            ended!(tracing::Level::DEBUG);
        }
    }
}

#[cfg(test)]
#[path = "report_tests.rs"]
mod tests;
