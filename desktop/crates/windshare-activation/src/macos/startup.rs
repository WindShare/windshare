use crate::launch::{StartupFailure, StartupFeedback};
use std::ffi::OsString;
use uuid::Uuid;

const REPORT_PREFIX: &str = "--report-startup-failure=";

/// A UUID keeps callers from choosing a filesystem path. Launch Services
/// supplies arguments only to a new instance, so reuse cannot redirect alerts.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct FailureEndpoint(Uuid);

impl FailureEndpoint {
    pub(super) fn new() -> Self {
        Self(Uuid::new_v4())
    }

    pub(super) fn argument(self) -> String {
        format!("{REPORT_PREFIX}{}", self.0)
    }

    pub(crate) fn parse(arguments: &[OsString]) -> Option<(Self, bool)> {
        let (first, rest) = arguments.split_first()?;
        let compact = match rest {
            [] => false,
            [flag] if flag == crate::launch::COMPACT_FLAG => true,
            _ => return None,
        };
        let id = first.to_str()?.strip_prefix(REPORT_PREFIX)?;
        Some((Self(Uuid::parse_str(id).ok()?), compact))
    }
}

impl StartupFeedback {
    pub(super) fn arguments<T>(
        self,
        compact: bool,
        open: impl FnOnce(FailureEndpoint) -> anyhow::Result<T>,
    ) -> (Vec<String>, Option<T>) {
        let mut arguments = Vec::new();
        let inbox = match self {
            Self::Application => None,
            Self::Launcher => {
                // The launcher still owns the exit/timeout fallback when binding
                // fails. A second dialog would block the failing process's exit.
                let endpoint = FailureEndpoint::new();
                arguments.push(endpoint.argument());
                open(endpoint)
                    .inspect_err(|error| {
                        tracing::warn!(
                            event = "activation.macos_startup_inbox_unavailable",
                            session = std::process::id(),
                            %error
                        );
                    })
                    .ok()
            }
        };
        if compact {
            arguments.push(crate::launch::COMPACT_FLAG.to_owned());
        }
        (arguments, inbox)
    }
}

// One tag keeps the reason independent of OS wording and localized diagnostics.
// The remainder of the existing datagram is still bounded UTF-8.
const APPLICATION: u8 = 0;
const LISTENER: u8 = 1;
const CONTROLLER: u8 = 2;
const MAX_DIAGNOSTIC_BYTES: usize = 1024;
const MAX_FAILURE_BYTES: usize = 1 + MAX_DIAGNOSTIC_BYTES;

impl StartupFailure {
    fn datagram(&self) -> Vec<u8> {
        let tag = match self {
            Self::Application(_) => APPLICATION,
            Self::Listener(_) => LISTENER,
            Self::Controller(_) => CONTROLLER,
        };
        let message = self.message();
        let end = message.floor_char_boundary(MAX_DIAGNOSTIC_BYTES);
        let mut bytes = Vec::with_capacity(1 + end);
        bytes.push(tag);
        bytes.extend_from_slice(&message.as_bytes()[..end]);
        bytes
    }

    fn from_datagram(bytes: &[u8]) -> Option<Self> {
        let (&tag, message) = bytes.split_first()?;
        let message = std::str::from_utf8(message).ok()?.to_owned();
        match tag {
            APPLICATION => Some(Self::Application(message)),
            LISTENER => Some(Self::Listener(message)),
            CONTROLLER => Some(Self::Controller(message)),
            _ => None,
        }
    }
}

#[cfg(any(target_os = "macos", all(test, target_os = "linux")))]
mod channel;

#[cfg(target_os = "macos")]
pub(super) use channel::FailureInbox;

#[cfg(test)]
#[path = "startup_tests.rs"]
mod tests;
