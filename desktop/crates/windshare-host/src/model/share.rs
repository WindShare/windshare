use crate::ConfigFailure;
use serde::Deserialize;
use std::{collections::BTreeMap, sync::Arc};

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
    pub omissions: Option<Arc<SourceOmissions>>,
    #[serde(flatten)]
    pub state: ShareState,
}

impl Share {
    pub const fn is_stopping(&self) -> bool {
        matches!(self.state, ShareState::Stopping { .. })
    }

    pub const fn is_sharing(&self) -> bool {
        matches!(self.state, ShareState::Sharing { .. })
    }

    /// A share ends when shutdown starts, even while relay cleanup is pending.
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
pub struct RelayAlternatives {
    pub retry_at_ms: Option<u64>,
}

#[derive(Clone, Debug, Deserialize, PartialEq, Eq)]
pub struct RelayAvailability {
    pub available: u32,
    pub total: u32,
    pub ever_ready: bool,
    pub terminal: u32,
    pub proxy_problem: Option<ProxyProblem>,
}

#[derive(Clone, Copy, Debug, Deserialize, PartialEq, Eq)]
pub enum ProxyProblem {
    #[serde(rename = "proxy_unavailable")]
    Connection,
    #[serde(rename = "proxy_auth")]
    Authentication,
    #[serde(rename = "proxy_certificate")]
    Certificate,
}

#[derive(Clone, Copy, Debug, Deserialize, PartialEq, Eq)]
pub struct ShareIdle {
    pub hours: u8,
    pub can_extend: bool,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum RelayStatus {
    Available,
    Recovering,
    WaitingForProxy(ProxyProblem),
    Unavailable,
}

impl RelayAvailability {
    pub const fn status(&self) -> RelayStatus {
        if self.available > 0 {
            RelayStatus::Available
        } else if let Some(problem) = self.proxy_problem {
            RelayStatus::WaitingForProxy(problem)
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
        relay_alternatives: Option<RelayAlternatives>,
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
        startup_retry_at_ms: Option<u64>,
        relay: Option<RelayAvailability>,
        error: Option<Failure>,
    },
    Sharing {
        task_id: String,
        url: String,
        #[serde(default)]
        backup_url: Option<String>,
        pickup: Option<Arc<crate::Pickup>>,
        relay: Option<RelayAvailability>,
        idle: Option<ShareIdle>,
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
    ProxyAuth,
    ProxyCertificate,
    ProxyConfig,
    ProxyUnavailable,
    SelectedRelaysUnavailable,
}

#[derive(Clone, Copy, Debug, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum RecoveryAction {
    Retry,
    CheckProxySettings,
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
    ShareIdleExpired,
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
    #[serde(default)]
    pub parent_hint: String,
    #[serde(flatten)]
    pub cause: SourceOmissionCause,
}

// Counts use the same tags as examples, without the per-collision evidence.
// Keep known variants in wire-name order for deterministic ties in the desktop summary.
#[derive(Clone, Debug, Deserialize, PartialEq, Eq, strum::EnumDiscriminants)]
#[serde(tag = "reason", rename_all = "snake_case")]
#[strum_discriminants(name(SourceOmissionReason), derive(Deserialize, PartialOrd, Ord))]
#[strum_discriminants(serde(rename_all = "snake_case"))]
#[cfg_attr(test, strum_discriminants(derive(strum::VariantArray)))]
pub enum SourceOmissionCause {
    AccessDenied,
    CloudPlaceholder,
    NameCollision {
        conflict_kind: SiblingConflictKind,
        #[serde(flatten)]
        members: CollisionMembers,
    },
    NativePathTooLong,
    PathTooDeep,
    PathTooLong,
    ReparsePoint,
    SpecialFile,
    SymbolicLink,
    UnrepresentableName,
    #[serde(other)]
    #[strum_discriminants(serde(other))]
    Unknown,
}

impl SourceOmissionCause {
    pub fn reason(&self) -> SourceOmissionReason {
        self.into()
    }
}

impl SourceOmissionReason {
    pub const fn is_path_limit(self) -> bool {
        matches!(
            self,
            Self::PathTooDeep | Self::PathTooLong | Self::NativePathTooLong
        )
    }
}

#[derive(Clone, Copy, Debug, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum SiblingConflictKind {
    CaseFold,
    Normalization,
    Duplicate,
    Mixed,
}

#[derive(Clone, Debug, Deserialize, PartialEq, Eq)]
#[serde(try_from = "CollisionPreview")]
pub enum CollisionMembers {
    Pair(String),
    Group { others: [String; 2], count: u64 },
}

#[derive(Deserialize)]
struct CollisionPreview {
    conflicting_names: Vec<String>,
    member_count: u64,
}

impl TryFrom<CollisionPreview> for CollisionMembers {
    type Error = &'static str;

    fn try_from(preview: CollisionPreview) -> Result<Self, Self::Error> {
        // The representative name lives on SourceOmission. A pair must identify
        // its partner, while a larger group includes two more native spellings.
        let mut names = preview.conflicting_names.into_iter();
        match (
            preview.member_count,
            names.next(),
            names.next(),
            names.next(),
        ) {
            (2, Some(other), None, None) => Ok(Self::Pair(other)),
            (count @ 3.., Some(a), Some(b), None) => Ok(Self::Group {
                others: [a, b],
                count,
            }),
            _ => Err("inconsistent collision member count and preview"),
        }
    }
}

#[derive(Clone, Debug, Deserialize, PartialEq, Eq)]
pub struct SourceOmissions {
    pub count: u64,
    #[serde(deserialize_with = "deserialize_reason_counts")]
    pub reason_counts: BTreeMap<SourceOmissionReason, u64>,
    pub remaining_count: u64,
    #[serde(default)]
    pub examples: Vec<SourceOmission>,
}

impl SourceOmissions {
    /// Limit the card before grouping labels, so two repairs with the same
    /// cause still occupy both slots. Details use the full ranked list.
    pub fn preview(&self) -> &[SourceOmission] {
        const CARD_EXAMPLE_LIMIT: usize = 2;
        &self.examples[..self.examples.len().min(CARD_EXAMPLE_LIMIT)]
    }

    // A repair may apply to skipped items outside the retained examples.
    fn reported_reasons(&self) -> impl Iterator<Item = SourceOmissionReason> {
        self.reason_counts
            .iter()
            .filter_map(|(&reason, &count)| (count > 0).then_some(reason))
    }

    pub fn has_path_limit(&self) -> bool {
        self.reported_reasons()
            .any(SourceOmissionReason::is_path_limit)
    }

    /// A new share can pick up source fixes. Path limits instead call for a closer root.
    pub fn has_source_repairs(&self) -> bool {
        use SourceOmissionReason as Reason;
        self.reported_reasons().any(|reason| {
            matches!(
                reason,
                Reason::AccessDenied
                    | Reason::CloudPlaceholder
                    | Reason::NameCollision
                    | Reason::UnrepresentableName
            )
        })
    }
}

fn deserialize_reason_counts<'de, D: serde::Deserializer<'de>>(
    deserializer: D,
) -> Result<BTreeMap<SourceOmissionReason, u64>, D::Error> {
    struct Counts;

    impl<'de> serde::de::Visitor<'de> for Counts {
        type Value = BTreeMap<SourceOmissionReason, u64>;

        fn expecting(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
            f.write_str("skipped item counts by reason")
        }

        fn visit_map<A: serde::de::MapAccess<'de>>(
            self,
            mut map: A,
        ) -> Result<Self::Value, A::Error> {
            // Several distinct wire keys may decode to Unknown. A normal map
            // insert would silently replace all but the last count.
            let mut counts = Self::Value::new();
            while let Some((reason, count)) = map.next_entry()? {
                let total = counts.entry(reason).or_default();
                *total = total.saturating_add(count);
            }
            Ok(counts)
        }
    }

    deserializer.deserialize_map(Counts)
}

#[derive(Clone, Copy, Debug, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum SetupConnectionProblem {
    Timeout,
    Certificate,
    Handshake,
    Dns,
    Refused,
    Interrupted,
    Unreachable,
    Proxy,
    ProxyAuth,
    ProxyCertificate,
    ProxyConfig,
    #[serde(other)]
    Unknown,
}

#[derive(Clone, Debug, Deserialize, PartialEq, Eq)]
pub struct Failure {
    pub code: String,
    pub message: String,
    #[serde(default)]
    pub engine_code: Option<String>,
    #[serde(default)]
    pub connection_problem: Option<SetupConnectionProblem>,
    #[serde(default)]
    pub destination_binding: Option<String>,
    #[serde(default)]
    pub retry_after_ms: Option<i64>,
    #[serde(default)]
    pub source_path: Option<String>,
    #[serde(default)]
    pub source_invalid_name: Option<Box<SourceInvalidName>>,
    #[serde(default)]
    pub selection_collision: Option<Box<SelectionCollision>>,
    #[serde(default)]
    pub config_failure: Option<Box<ConfigFailure>>,
}

impl Failure {
    pub const CODE_RECEIVE_SELECTION_TOO_LARGE: &'static str = "receive_selection_too_large";
    pub const CODE_OUTPUT_OPERATION_ALREADY_RUNNING: &'static str =
        "output_operation_already_running";
    pub const CODE_QUEUE_FULL: &'static str = "command_queue_full";
    pub const CODE_HOST_UNAVAILABLE: &'static str = "host_unavailable";
    pub const CODE_REQUEST_TOO_LARGE: &'static str = "request_too_large";
    pub const CODE_SETUP_REVOCATION_PENDING: &'static str = "setup_revocation_pending";

    #[must_use]
    pub fn new(code: impl Into<String>, message: impl Into<String>) -> Self {
        Self {
            code: code.into(),
            message: message.into(),
            engine_code: None,
            connection_problem: None,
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
