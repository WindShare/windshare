use super::{Operation, Protocol, ProtocolClose, counters::Incident};
use crate::{connection::Closure, node::Metrics};
use tokio::time::Instant;
use tokio_tungstenite::tungstenite::protocol::frame::coding::CloseCode;
use windshare_relay_core::lifecycle::ConnectionRef;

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
    pub(in crate::connection) read_error: Option<&'static str>,
    pub(in crate::connection) write_error: Option<&'static str>,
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

    fn routine_departure(&self) -> bool {
        matches!(
            self.end,
            End::Closing(Trigger::Shutdown | Trigger::GenerationRetired, _)
        ) || (matches!(self.end, End::Closing(Trigger::PeerClose, _))
            && matches!(
                self.peer_close,
                PeerClose::WithoutCode | PeerClose::Code(CloseCode::Normal | CloseCode::Away)
            ))
    }

    fn account(&self) -> Option<Incident> {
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
        // Count all evidence but emit at most one detail, prioritizing impact.
        let info = self.protocol.as_ref();
        match self.end {
            End::BeforeTasks(Trigger::SetupFailed | Trigger::ActorUnavailable)
            | End::Running
            | End::Closing(Trigger::TaskFailed | Trigger::ActorUnavailable, _) => {
                Some(Incident::Internal)
            }
            End::Closing(..) if info.is_none() => Some(Incident::Internal),
            // Count every affected session, including ordinary page exits.
            // An expected departure alone does not warrant a warning.
            _ if !self.routine_departure() && info.is_some_and(|p| p.active_disconnected != 0) => {
                Some(Incident::Session)
            }
            _ if self.cleanup == Cleanup::DeadlineExpired => Some(Incident::Drain),
            _ if self.write_error.is_some() => Some(Incident::Write),
            _ if self.read_error.is_some() => Some(Incident::Read),
            _ if info.and_then(|p| p.close) == Some(ProtocolClose::Silent) => {
                Some(Incident::Silent)
            }
            _ => None,
        }
    }
}

impl Drop for Report {
    fn drop(&mut self) {
        let warn = self
            .account()
            .is_some_and(|incident| self.metrics.lifecycle().permit(incident));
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
                    connection_id = self.connection.id.get(),
                    generation = self.connection.generation.get(),
                    duration_ms = self.started.elapsed().as_millis().try_into().unwrap_or(u64::MAX),
                    operation = info.and_then(|p| p.operation).map(Operation::label),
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
                    read_error = self.read_error,
                    write_error = self.write_error,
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
