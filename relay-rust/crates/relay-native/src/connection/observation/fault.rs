use std::io::ErrorKind;
use tokio_tungstenite::tungstenite::{Error, error::ProtocolError};

/// Keep the evidence independent of the operation and the severity assigned at release.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(in crate::connection) enum Fault {
    Reset,
    Aborted,
    BrokenPipe,
    TimedOut,
    Io,
    MissingClose,
    SendAfterClose,
    Protocol,
    Closed,
    Capacity,
    WebSocket,
}

impl From<&Error> for Fault {
    fn from(error: &Error) -> Self {
        match error {
            Error::Io(error) => match error.kind() {
                ErrorKind::ConnectionReset => Self::Reset,
                ErrorKind::ConnectionAborted => Self::Aborted,
                ErrorKind::BrokenPipe => Self::BrokenPipe,
                ErrorKind::TimedOut => Self::TimedOut,
                _ => Self::Io,
            },
            Error::Protocol(ProtocolError::ResetWithoutClosingHandshake) => Self::MissingClose,
            Error::Protocol(ProtocolError::SendAfterClosing) => Self::SendAfterClose,
            Error::Protocol(_) => Self::Protocol,
            Error::ConnectionClosed | Error::AlreadyClosed => Self::Closed,
            Error::Capacity(_) => Self::Capacity,
            _ => Self::WebSocket,
        }
    }
}

impl Fault {
    pub(super) fn is_disconnect(self) -> bool {
        matches!(
            self,
            Self::MissingClose | Self::Closed | Self::Reset | Self::Aborted | Self::BrokenPipe
        )
    }

    pub(super) fn label(self) -> &'static str {
        match self {
            Self::Reset => "connection_reset",
            Self::Aborted => "connection_aborted",
            Self::BrokenPipe => "broken_pipe",
            Self::TimedOut => "timed_out",
            Self::Io => "io",
            Self::MissingClose => "missing_close_handshake",
            Self::SendAfterClose => "send_after_close",
            Self::Protocol => "protocol",
            Self::Closed => "closed",
            Self::Capacity => "capacity",
            Self::WebSocket => "websocket",
        }
    }
}
