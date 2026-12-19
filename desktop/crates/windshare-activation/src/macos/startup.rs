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

#[cfg(any(target_os = "macos", all(test, target_os = "linux")))]
mod channel;

#[cfg(target_os = "macos")]
pub(super) use channel::FailureInbox;

#[cfg(test)]
#[path = "startup_tests.rs"]
mod tests;
