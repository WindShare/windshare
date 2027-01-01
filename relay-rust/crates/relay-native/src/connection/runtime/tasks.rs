use super::{Closure, PeerClose, Report, Trigger};
use anyhow::{Result, anyhow};
use tokio::task::JoinError;
use tokio_tungstenite::tungstenite::{
    Error, error::ProtocolError, protocol::frame::coding::CloseCode,
};

pub(super) enum ReaderExit {
    Close(Option<CloseCode>),
    EndOfStream,
    InvalidFrame,
}

pub(super) enum Completion {
    Read(Result<ReaderExit>),
    Write(Result<()>),
}

// Both select and the drain loop can reap either task. Observe at the point
// of consumption so a timeout cannot erase an already joined task's evidence.
pub(super) fn observe(
    completion: Result<Completion, JoinError>,
    report: &mut Report,
) -> (Closure, Trigger, Result<()>) {
    match completion {
        Ok(Completion::Read(Ok(ReaderExit::Close(code)))) => {
            report.peer_close = code.map_or(PeerClose::WithoutCode, PeerClose::Code);
            (Closure::Drain, Trigger::PeerClose, Ok(()))
        }
        Ok(Completion::Read(Ok(ReaderExit::EndOfStream))) => {
            (Closure::Abort, Trigger::EndOfStream, Ok(()))
        }
        Ok(Completion::Read(Ok(ReaderExit::InvalidFrame))) => (
            Closure::Abort,
            Trigger::InvalidFrame,
            Err(anyhow!("expected a binary relay frame")),
        ),
        Ok(Completion::Write(Ok(()))) => {
            report.writer_drained = true;
            (Closure::Drain, Trigger::WriterDrained, Ok(()))
        }
        Ok(Completion::Read(Err(error))) => {
            failed(error, Trigger::ReadError, &mut report.read_error)
        }
        Ok(Completion::Write(Err(error))) => {
            failed(error, Trigger::WriteError, &mut report.write_error)
        }
        Err(error) => (Closure::Abort, Trigger::TaskFailed, Err(error.into())),
    }
}

fn failed(
    error: anyhow::Error,
    trigger: Trigger,
    detail: &mut Option<&'static str>,
) -> (Closure, Trigger, Result<()>) {
    // Mailbox sends can fail in either task without a socket fault.
    let Some(ws) = error.downcast_ref::<Error>() else {
        return (Closure::Abort, Trigger::ActorUnavailable, Err(error));
    };
    *detail = Some(match ws {
        Error::Io(error) => match error.kind() {
            std::io::ErrorKind::ConnectionReset => "connection_reset",
            std::io::ErrorKind::BrokenPipe => "broken_pipe",
            std::io::ErrorKind::TimedOut => "timed_out",
            _ => "io",
        },
        Error::Protocol(ProtocolError::ResetWithoutClosingHandshake) => "missing_close_handshake",
        Error::Protocol(_) => "protocol",
        Error::ConnectionClosed | Error::AlreadyClosed => "closed",
        Error::Capacity(_) => "capacity",
        _ => "websocket",
    });
    (Closure::Abort, trigger, Err(error))
}
