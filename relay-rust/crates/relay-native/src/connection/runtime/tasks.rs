use super::{Closure, PeerClose, Report, Trigger};
use crate::connection::observation::Fault;
use anyhow::{Result, anyhow};
use tokio::task::JoinError;
use tokio_tungstenite::tungstenite::{Error, protocol::frame::coding::CloseCode};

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
    detail: &mut Option<Fault>,
) -> (Closure, Trigger, Result<()>) {
    // Mailbox sends can fail in either task without a socket fault.
    let Some(ws) = error.downcast_ref::<Error>() else {
        return (Closure::Abort, Trigger::ActorUnavailable, Err(error));
    };
    *detail = Some(Fault::from(ws));
    (Closure::Abort, trigger, Err(error))
}
