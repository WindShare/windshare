use crate::ConfigFailure;
use serde::Deserialize;

#[cfg(test)]
#[path = "share_tests.rs"]
mod tests;

#[derive(Clone, Debug, Deserialize, PartialEq, Eq)]
pub struct Share {
    pub operation_id: String,
    #[serde(default)]
    pub created_at_ms: u64,
    pub selection: Option<Selection>,
    #[serde(default)]
    pub omissions: Option<SourceOmissions>,
    #[serde(flatten)]
    pub state: ShareState,
}

impl Share {
    pub const fn is_stopping(&self) -> bool {
        matches!(self.state, ShareState::Stopping { .. })
    }

    /// True once the user's stop or cancel has taken effect (either tearing down
    /// remote relays in the background or fully settled).
    pub const fn is_ended(&self) -> bool {
        matches!(
            self.state,
            ShareState::Stopping { .. } | ShareState::Finished { .. }
        )
    }

    pub const fn failure(&self) -> Option<&Failure> {
        match &self.state {
            ShareState::AwaitingConfiguration { error, .. }
            | ShareState::AwaitingNetwork { error, .. }
            | ShareState::Preparing { error, .. }
            | ShareState::Finished { error, .. } => error.as_ref(),
            ShareState::AwaitingAuthorization { .. }
            | ShareState::Admitting
            | ShareState::Sharing { .. }
            | ShareState::Stopping { .. } => None,
        }
    }

    pub fn error(&self) -> Option<&str> {
        match &self.state {
            ShareState::AwaitingConfiguration { error, .. }
            | ShareState::AwaitingNetwork { error, .. }
            | ShareState::Preparing { error, .. } => {
                error.as_ref().map(|failure| failure.message.as_str())
            }
            ShareState::Finished { result, error, .. } => error
                .as_ref()
                .map(|failure| failure.message.as_str())
                .or_else(|| {
                    [&result.error, &result.cleanup_error]
                        .into_iter()
                        .find(|message| !message.is_empty())
                        .map(String::as_str)
                }),
            ShareState::AwaitingAuthorization { .. }
            | ShareState::Admitting
            | ShareState::Sharing { .. }
            | ShareState::Stopping { .. } => None,
        }
    }
}

#[derive(Clone, Debug, Deserialize, PartialEq, Eq)]
#[serde(tag = "kind", rename_all = "snake_case")]
pub enum ShareAuthorization {
    SelfHosted { relay_url: String },
    Official,
}

#[derive(Clone, Debug, Deserialize, PartialEq, Eq)]
pub struct RelayAvailability {
    pub available: u32,
    pub total: u32,
    pub ever_ready: bool,
    pub terminal: u32,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum RelayStatus {
    Available,
    Recovering,
    Unavailable,
}

impl RelayAvailability {
    pub const fn status(&self) -> RelayStatus {
        if self.available > 0 {
            RelayStatus::Available
        } else if self.total > 0 && self.terminal == self.total {
            RelayStatus::Unavailable
        } else {
            RelayStatus::Recovering
        }
    }
}

#[derive(Clone, Debug, Deserialize, PartialEq, Eq)]
#[serde(tag = "state", rename_all = "snake_case")]
pub enum ShareState {
    AwaitingAuthorization {
        authorization: ShareAuthorization,
    },
    AwaitingConfiguration {
        blocking: CreationBlock,
        error: Option<Failure>,
    },
    AwaitingNetwork {
        blocking: CreationBlock,
        error: Option<Failure>,
    },
    Admitting,
    Preparing {
        task_id: String,
        error: Option<Failure>,
    },
    Sharing {
        task_id: String,
        url: String,
        #[serde(default)]
        backup_url: Option<String>,
        relay: Option<RelayAvailability>,
    },
    Stopping {
        #[serde(default)]
        task_id: Option<String>,
    },
    Finished {
        result: Completion,
        error: Option<Failure>,
        authorization: Option<ShareAuthorization>,
    },
}

#[derive(Clone, Copy, Debug, Deserialize, PartialEq, Eq)]
pub struct CreationBlock {
    pub reason: BlockingReason,
    pub recovery: RecoveryAction,
    pub retry_at_ms: Option<u64>,
}

#[derive(Clone, Copy, Debug, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum BlockingReason {
    SettingsUnavailable,
    ConfigurationRequired,
    FrontendRequired,
    Unprovisioned,
    InvalidNetworkConfiguration,
    TrustStateUnreadable,
    TrustStateInvalid,
    TrustStateUnwritable,
    DirectoryUnavailable,
    NoRelayCandidates,
    SelectedRelaysUnavailable,
    AliasUnavailable,
}

#[derive(Clone, Copy, Debug, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum RecoveryAction {
    Retry,
    Configure,
    RepairSettings,
    RepairTrustState,
    ReplaceBuild,
}

#[derive(Clone, Debug, Deserialize, PartialEq, Eq)]
pub struct Completion {
    pub outcome: Outcome,
    pub stop_reason: StopReason,
    #[serde(default)]
    pub error: String,
    #[serde(default)]
    pub cleanup_error: String,
}

#[derive(Clone, Copy, Debug, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum Outcome {
    Stopped,
    Cancelled,
    Failed,
}

#[derive(Clone, Copy, Debug, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum StopReason {
    None,
    Cancelled,
    ShareStopped,
    ApplicationClosed,
}

#[derive(Clone, Debug, Deserialize, PartialEq, Eq)]
pub struct Selection {
    pub count: u64,
    pub root: Option<SelectedRoot>,
}

#[derive(Clone, Debug, Deserialize, PartialEq, Eq)]
#[serde(tag = "kind", rename_all = "snake_case")]
pub enum SelectedRoot {
    File { name: String, file_size: u64 },
    Directory { name: String },
}

#[derive(Clone, Debug, Deserialize, PartialEq, Eq)]
pub struct SelectionCollision {
    pub first_path: String,
    pub second_path: String,
}

#[derive(Clone, Debug, Deserialize, PartialEq, Eq)]
#[serde(tag = "reason", rename_all = "snake_case")]
pub enum SourceInvalidName {
    InvalidUtf8,
    EmptyOrRelative,
    TooLong,
    PathSeparator,
    ControlOrFormat {
        #[serde(default)]
        code_point: Option<String>,
    },
    #[serde(other)]
    Unknown,
}

#[derive(Clone, Debug, Deserialize, PartialEq, Eq)]
pub struct SourceOmission {
    pub name: String,
    #[serde(flatten)]
    pub cause: SourceOmissionCause,
}

#[derive(Clone, Debug, Deserialize, PartialEq, Eq)]
#[serde(tag = "reason", rename_all = "snake_case")]
pub enum SourceOmissionCause {
    AccessDenied,
    NameCollision {
        conflicting_name: String,
    },
    UnrepresentableName,
    CloudPlaceholder,
    SymbolicLink,
    ReparsePoint,
    SpecialFile,
    #[serde(other)]
    Unknown,
}

#[derive(Clone, Debug, Deserialize, PartialEq, Eq)]
pub struct SourceOmissions {
    pub count: u64,
    pub reason_counts: std::collections::BTreeMap<String, u64>,
    #[serde(default)]
    pub preview: Vec<SourceOmission>,
}

impl SourceOmissions {
    pub fn remaining_count(&self) -> u64 {
        // A conflict occupies one preview slot but identifies two skipped items.
        self.preview.iter().fold(self.count, |remaining, item| {
            let represented = match item.cause {
                SourceOmissionCause::NameCollision { .. } => 2,
                _ => 1,
            };
            remaining.saturating_sub(represented)
        })
    }
}

#[derive(Clone, Debug, Deserialize, PartialEq, Eq)]
pub struct Failure {
    pub code: String,
    pub message: String,
    #[serde(default)]
    pub engine_code: Option<String>,
    #[serde(default)]
    pub destination_binding: Option<String>,
    #[serde(default)]
    pub retry_after_ms: Option<i64>,
    #[serde(default)]
    pub source_path: Option<String>,
    #[serde(default)]
    pub source_invalid_name: Option<Box<SourceInvalidName>>,
    #[serde(default)]
    pub selection_collision: Option<SelectionCollision>,
    #[serde(default)]
    pub config_failure: Option<Box<ConfigFailure>>,
}

impl Failure {
    pub const CODE_RECEIVE_SELECTION_TOO_LARGE: &'static str = "receive_selection_too_large";
    pub const CODE_REQUEST_TOO_LARGE: &'static str = "request_too_large";

    #[must_use]
    pub fn new(code: impl Into<String>, message: impl Into<String>) -> Self {
        Self {
            code: code.into(),
            message: message.into(),
            engine_code: None,
            destination_binding: None,
            retry_after_ms: None,
            source_path: None,
            source_invalid_name: None,
            selection_collision: None,
            config_failure: None,
        }
    }
}

impl From<String> for Failure {
    fn from(message: String) -> Self {
        Self::new("request_rejected", message)
    }
}
