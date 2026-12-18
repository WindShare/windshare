use crate::Failure;
use serde::{Deserialize, Serialize};

#[cfg(test)]
#[path = "receive_tests.rs"]
mod tests;

#[derive(Clone, Copy, Debug, Default, Deserialize, Serialize, PartialEq, Eq)]
pub enum ReceiveConnectivity {
    #[default]
    #[serde(rename = "auto")]
    Auto,
    #[serde(rename = "relay-only")]
    RelayOnly,
    #[serde(rename = "p2p-only")]
    P2pOnly,
}

impl ReceiveConnectivity {
    pub const fn as_str(self) -> &'static str {
        match self {
            Self::Auto => "auto",
            Self::RelayOnly => "relay-only",
            Self::P2pOnly => "p2p-only",
        }
    }
}

#[derive(Clone, Copy, Debug, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum ReceiveContentPath {
    Relay,
    Direct,
    DirectAndRelay,
}

#[derive(Clone, Copy, Debug, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum ReceiveSessionState {
    NeedsKey,
    Connecting,
    Connected,
    Reconnecting,
    Stopped,
    Failed,
}

#[derive(Clone, Copy, Debug, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum ReceiveEntryKind {
    File,
    Directory,
}

/// Short hex prefix length used solely when presenting a non-root directory
/// whose valid catalog name consists entirely of whitespace.
const BREADCRUMB_FALLBACK_ID_PREFIX_LEN: usize = 8;

#[derive(Clone, Debug, Deserialize, PartialEq, Eq)]
pub struct ReceiveBreadcrumb {
    pub directory_id: String,
    #[serde(default)]
    pub name: String,
}

impl ReceiveBreadcrumb {
    /// Returns a visible display label for a non-root breadcrumb without
    /// altering the canonical catalog component stored in `name`.
    pub fn display_name(&self) -> Option<&str> {
        if self.name.is_empty() {
            return None;
        }
        if !self.name.trim().is_empty() {
            return Some(self.name.as_str());
        }
        let end = self
            .directory_id
            .floor_char_boundary(BREADCRUMB_FALLBACK_ID_PREFIX_LEN.min(self.directory_id.len()));
        let prefix = &self.directory_id[..end];
        (!prefix.is_empty()).then_some(prefix)
    }
}

#[derive(Clone, Debug, Deserialize, PartialEq, Eq)]
pub struct ReceiveEntry {
    pub kind: ReceiveEntryKind,
    pub node_id: String,
    pub name: String,
    pub canonical_path: String,
    #[serde(default)]
    pub size: Option<u64>,
    #[serde(default)]
    pub modified_at_ms: Option<i64>,
}

#[derive(Clone, Debug, Default, Deserialize, PartialEq, Eq)]
pub struct BrowseLoading {
    #[serde(default)]
    pub directory_name: String,
    #[serde(default)]
    pub discovered_entries: Option<u64>,
}

/// Pairs a directory browse failure with whether retrying the same directory
/// target on this share link can plausibly succeed.
#[derive(Clone, Debug, Deserialize, PartialEq, Eq)]
pub struct ReceivePageError {
    pub failure: Failure,
    #[serde(default)]
    pub retryable: bool,
}

impl ReceivePageError {
    #[must_use]
    pub const fn new(failure: Failure, retryable: bool) -> Self {
        Self { failure, retryable }
    }

    #[must_use]
    pub fn is_source_changed(&self) -> bool {
        self.failure.engine_code.as_deref() == Some("source_changed")
    }
}

#[derive(Clone, Debug, Deserialize, PartialEq, Eq)]
pub struct ReceiveSession {
    pub session_id: String,
    pub state: ReceiveSessionState,
    #[serde(default)]
    pub share_id: String,
    #[serde(default)]
    pub connectivity: Option<ReceiveConnectivity>,
    #[serde(default)]
    pub share_instance: String,
    #[serde(default)]
    pub synthetic_root: String,
    #[serde(default)]
    pub content_path: Option<ReceiveContentPath>,
    #[serde(default)]
    pub breadcrumbs: Vec<ReceiveBreadcrumb>,
    #[serde(default)]
    pub current_directory: String,
    #[serde(default)]
    pub page_index: u32,
    #[serde(default)]
    pub page_count: u32,
    #[serde(default)]
    pub root_loaded: bool,
    #[serde(default)]
    pub browse_loading: Option<BrowseLoading>,
    #[serde(default)]
    pub omitted_count: u64,
    #[serde(default)]
    pub entries: Vec<ReceiveEntry>,
    #[serde(default)]
    pub single_file: Option<ReceiveEntry>,
    #[serde(default)]
    pub single_file_source_changed: bool,
    #[serde(default)]
    pub page_error: Option<ReceivePageError>,
    #[serde(default)]
    pub error: Option<Failure>,
}

impl ReceiveSession {
    pub const fn has_more(&self) -> bool {
        self.page_count > 0 && self.page_index < self.page_count - 1
    }

    pub const fn has_pagination(&self) -> bool {
        self.page_count > 1 || self.page_index > 0
    }

    pub const fn is_loading_page(&self) -> bool {
        self.browse_loading.is_some()
    }

    pub const fn is_busy(&self) -> bool {
        self.is_loading_page()
            || matches!(
                self.state,
                ReceiveSessionState::Connecting | ReceiveSessionState::Reconnecting
            )
    }

    pub const fn can_browse(&self) -> bool {
        matches!(
            self.state,
            ReceiveSessionState::Connected | ReceiveSessionState::Reconnecting
        )
    }

    pub const fn can_download(&self) -> bool {
        matches!(
            self.state,
            ReceiveSessionState::Connected | ReceiveSessionState::Reconnecting
        ) && !self.single_file_source_changed
    }

    pub const fn is_in_subdirectory(&self) -> bool {
        self.breadcrumbs.len() > 1
    }

    /// True when the root directory itself failed permanently on this share link
    /// (for example, a single-folder share whose sole root folder was replaced).
    /// Subdirectory browse failures keep parent entries intact so sibling items
    /// remain usable on the same link.
    pub fn is_root_permanently_unavailable(&self) -> bool {
        self.entries.is_empty()
            && !self.is_in_subdirectory()
            && self.page_error.as_ref().is_some_and(|err| !err.retryable)
    }

    pub fn can_refresh_page(&self) -> bool {
        matches!(self.state, ReceiveSessionState::Connected)
            && !self.is_loading_page()
            && !self.is_root_permanently_unavailable()
    }

    pub fn current_directory_display_name(&self) -> Option<&str> {
        self.breadcrumbs
            .last()
            .and_then(ReceiveBreadcrumb::display_name)
    }

    pub fn current_canonical_path(&self) -> Option<String> {
        let parts: Vec<&str> = self
            .breadcrumbs
            .iter()
            .map(|crumb| crumb.name.as_str())
            .filter(|name| !name.is_empty())
            .collect();
        (!parts.is_empty()).then(|| parts.join("/"))
    }

    pub fn ancestry_ids(&self) -> Vec<&str> {
        if !self.breadcrumbs.is_empty() {
            return self
                .breadcrumbs
                .iter()
                .map(|crumb| crumb.directory_id.as_str())
                .collect();
        }
        if !self.current_directory.is_empty() {
            return vec![self.current_directory.as_str()];
        }
        if !self.synthetic_root.is_empty() {
            return vec![self.synthetic_root.as_str()];
        }
        Vec::new()
    }
}

#[derive(Clone, Copy, Debug, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum ReceiveTransferState {
    Preparing,
    Downloading,
    Reconnecting,
    Pausing,
    Paused,
    Completed,
    Partial,
    Failed,
    Cancelled,
}

impl ReceiveTransferState {
    pub const fn is_active(self) -> bool {
        matches!(
            self,
            Self::Preparing | Self::Downloading | Self::Reconnecting | Self::Pausing
        )
    }
}

#[derive(Clone, Copy, Debug, Default, Deserialize, Serialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum ReceiveTransferKind {
    File,
    #[default]
    Directory,
    Selection,
}

#[derive(Clone, Debug, Deserialize, PartialEq, Eq)]
#[serde(tag = "kind", content = "path", rename_all = "snake_case")]
pub enum ReceiveReviewTarget {
    TemporaryFile(String),
    DestinationFile(String),
    Directory(String),
}

#[derive(Clone, Debug, Deserialize, PartialEq, Eq)]
pub struct ReceiveItemFailure {
    pub path: String,
    pub kind: String,
    #[serde(default)]
    pub review_target: Option<ReceiveReviewTarget>,
    #[serde(default)]
    pub restart_id: Option<String>,
}

/// Models whether this specific transfer can continue or restart using its share link.
///
/// `ShareStopped` is share-wide, `ReopenNeeded` is process-session attachment,
/// and `SourceChanged` disables transfer-row recovery when every remaining
/// unfinished item changed on the sender (whole-share single-file exhaustion is
/// additionally projected via `ReceiveSession::single_file_source_changed` while
/// multi-file sibling items remain usable on the same link).
#[derive(Clone, Copy, Debug, Default, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum ReceiveContinuation {
    /// This transfer can continue or restart using its share link right now.
    #[default]
    Ready,
    /// Retained cross-restart transfer waiting for the user to reopen the original share link.
    ReopenNeeded,
    /// The share ended; this link cannot continue or redownload any transfer.
    ShareStopped,
    /// Every remaining unfinished item in this transfer changed on the sender; a new share link is required.
    SourceChanged,
}

impl ReceiveContinuation {
    pub const fn cannot_continue_on_link(self) -> bool {
        matches!(self, Self::ShareStopped | Self::SourceChanged)
    }

    pub const fn needs_reopen(self) -> bool {
        matches!(self, Self::ReopenNeeded)
    }
}

#[derive(Clone, Copy, Debug, Deserialize, Serialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum ReceiveCleanupScope {
    /// Local destination/checkpoint teardown failure that leaves on-disk state requiring attention.
    Output,
    /// Non-output runtime/connection teardown failure whose on-disk files and checkpoints remain intact.
    Runtime,
}

#[derive(Serialize)]
pub struct DiscardIntent {
    receive_operation_id: String,
    policy: DiscardPolicy,
}

#[derive(Serialize)]
#[serde(rename_all = "snake_case")]
enum DiscardPolicy {
    IfNoProgress,
    AllowProgressLoss,
}

impl DiscardIntent {
    pub const fn if_no_progress(receive_operation_id: String) -> Self {
        Self {
            receive_operation_id,
            policy: DiscardPolicy::IfNoProgress,
        }
    }

    pub const fn allow_progress_loss(receive_operation_id: String) -> Self {
        Self {
            receive_operation_id,
            policy: DiscardPolicy::AllowProgressLoss,
        }
    }
}

#[derive(Clone, Debug, Deserialize, PartialEq, Eq)]
#[serde(tag = "command")]
pub enum DiscardPrompt {
    #[serde(rename = "receive_discard")]
    Clear { request_id: String },
    #[serde(rename = "receive_redownload")]
    Redownload { request_id: String },
}

/// A missing or unreadable inventory cannot authorize a silent discard.
#[derive(Clone, Copy, Debug, Default, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum ReceiveCheckpointProgress {
    #[default]
    Unknown,
    Empty,
    /// Includes guarded checkpoints that are not yet reusable.
    Present,
}

#[allow(clippy::struct_excessive_bools)]
#[derive(Clone, Debug, Deserialize, PartialEq, Eq)]
pub struct ReceiveTransfer {
    pub operation_id: String,
    #[serde(default)]
    pub receive_operation_id: String,
    #[serde(default)]
    pub session_id: String,
    #[serde(default)]
    pub share_instance: String,
    #[serde(default)]
    pub retained: bool,
    #[serde(default)]
    pub continuation: ReceiveContinuation,
    #[serde(default)]
    pub external_running: bool,
    #[serde(default)]
    pub attention: String,
    pub name: String,
    #[serde(default)]
    pub kind: ReceiveTransferKind,
    #[serde(default)]
    pub target_path: String,
    #[serde(default)]
    pub destination: String,
    pub destination_root: String,
    #[serde(default)]
    pub destination_adjusted: bool,
    #[serde(default)]
    pub created_at_ms: i64,
    pub state: ReceiveTransferState,
    #[serde(default)]
    pub content_path: Option<ReceiveContentPath>,
    #[serde(default)]
    pub discovered_files: u64,
    #[serde(default)]
    pub discovered_bytes: u64,
    #[serde(default)]
    pub published_files: u64,
    #[serde(default)]
    pub published_bytes: u64,
    #[serde(default)]
    pub completed_bytes: u64,
    #[serde(default)]
    pub restart_reusable_bytes: u64,
    /// Historical checkpoints that retry must verify before crediting progress.
    #[serde(default)]
    pub unverified_bytes: u64,
    #[serde(default)]
    pub checkpoint_progress: ReceiveCheckpointProgress,
    #[serde(default)]
    pub discard_prompt: Option<DiscardPrompt>,
    #[serde(default)]
    pub bytes_per_second: u64,
    #[serde(default)]
    pub discovery_complete: bool,
    #[serde(default)]
    pub counters_exact: bool,
    #[serde(default)]
    pub source_omitted_entries: u64,
    #[serde(default)]
    pub has_source_drift: bool,
    #[serde(default)]
    pub can_pause: bool,
    #[serde(default)]
    pub can_resume: bool,
    #[serde(default)]
    pub can_redownload: bool,
    #[serde(default)]
    pub can_discard: bool,
    #[serde(default)]
    pub can_dismiss: bool,
    #[serde(default)]
    pub error: Option<Failure>,
    #[serde(default)]
    pub cleanup_error: Option<Failure>,
    #[serde(default)]
    pub cleanup_scope: Option<ReceiveCleanupScope>,
    #[serde(default)]
    pub item_failures: Vec<ReceiveItemFailure>,
    #[serde(default)]
    pub omitted_item_failures: u64,
    #[serde(default)]
    pub name_adjustments_count: u64,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum ReceiveRecoveryIntent {
    None,
    Resume,
    Retry,
    Redownload,
    /// An idle inventory identified specific files the user can inspect.
    ReviewFiles,
    /// Preserve the original operation before offering a full restart.
    RetryOrRedownload,
    OpenLink,
}

impl ReceiveTransfer {
    pub const ATTENTION_CLEANUP_PENDING: &'static str = "cleanup_pending";
    pub const ATTENTION_UNCLAIMED_STAGE: &'static str = "stage-ownership-unknown";
    pub const ATTENTION_DESTINATION_OWNERSHIP_UNKNOWN: &'static str =
        "destination-ownership-unknown";
    pub const ATTENTION_LEASE_OWNERSHIP_UNKNOWN: &'static str = "lease-ownership-unknown";

    pub const fn is_active(&self) -> bool {
        self.state.is_active() && !self.external_running
    }

    pub fn is_cleanup_pending(&self) -> bool {
        matches!(
            self.attention.as_str(),
            Self::ATTENTION_CLEANUP_PENDING | Self::ATTENTION_UNCLAIMED_STAGE
        )
    }

    pub fn cleanup_review_directory(&self) -> Option<std::path::PathBuf> {
        const SCRATCH: &str = ".windshare-tmp";
        let root = std::path::Path::new(&self.destination_root);
        let id = &self.receive_operation_id;
        (self.attention == Self::ATTENTION_UNCLAIMED_STAGE
            && root.is_absolute()
            && !id.is_empty()
            && id.bytes().all(|byte| byte.is_ascii_hexdigit()))
        .then(|| root.join(SCRATCH).join(id))
    }

    /// True when `attention` names a specific actionable wire reason rather
    /// than a generic fallback attention marker.
    pub fn has_specific_attention(&self) -> bool {
        matches!(
            self.attention.as_str(),
            Self::ATTENTION_CLEANUP_PENDING
                | Self::ATTENTION_UNCLAIMED_STAGE
                | Self::ATTENTION_DESTINATION_OWNERSHIP_UNKNOWN
                | Self::ATTENTION_LEASE_OWNERSHIP_UNKNOWN
        )
    }

    pub const fn is_clearable_completed(&self) -> bool {
        matches!(self.state, ReceiveTransferState::Completed) && self.can_dismiss
    }

    pub const fn can_reveal_output(&self) -> bool {
        matches!(self.state, ReceiveTransferState::Completed)
            || (!self.is_active() && !self.external_running && self.published_files > 0)
    }

    /// Discard and Redownload retire the same operation. Retry cleanup has
    /// already crossed that boundary, and exhausted links cannot reuse progress.
    pub fn should_confirm_discard(&self) -> bool {
        self.can_discard
            && !self.is_cleanup_pending()
            && !self.continuation.cannot_continue_on_link()
            && !matches!(self.checkpoint_progress, ReceiveCheckpointProgress::Empty)
    }

    /// Pairs any cleanup failure with its effective scope, failing closed as
    /// `Output` when a cleanup error arrives without an explicit scope so local
    /// disk safety and inspection gating are never weakened.
    pub const fn cleanup_failure(&self) -> Option<(&Failure, ReceiveCleanupScope)> {
        match self.cleanup_error.as_ref() {
            Some(failure) => {
                let scope = match self.cleanup_scope {
                    Some(scope) => scope,
                    None => ReceiveCleanupScope::Output,
                };
                Some((failure, scope))
            }
            None => None,
        }
    }

    /// True when an output-scoped (or unclassified, failing closed) cleanup
    /// failure is present, indicating on-disk state may require attention.
    pub const fn has_output_cleanup_error(&self) -> bool {
        matches!(
            self.cleanup_failure(),
            Some((_, ReceiveCleanupScope::Output))
        )
    }

    /// True when a blocking transfer error or an output-scoped (or
    /// unclassified, failing closed) cleanup failure is present, excluding
    /// non-blocking runtime teardown notes.
    pub const fn has_blocking_error(&self) -> bool {
        self.error.is_some() || self.has_output_cleanup_error()
    }

    /// True when the transfer paused because of a blocking fault (such as disk
    /// full, a broken session, or an output cleanup failure) rather than an
    /// explicit user pause (even if non-output runtime teardown also failed).
    pub const fn is_fault_paused(&self) -> bool {
        matches!(self.state, ReceiveTransferState::Paused) && self.has_blocking_error()
    }

    /// True when an idle transfer ended solely because its share stopped and
    /// its dead scratch checkpoint retired cleanly, leaving no blocking error,
    /// output cleanup failure, attention, source-drift notice, or item failures
    /// that require user action (advisory runtime teardown notes stay in details
    /// without raising attention alerts).
    pub const fn is_quietly_share_stopped(&self) -> bool {
        matches!(self.continuation, ReceiveContinuation::ShareStopped)
            && self.attention.is_empty()
            && !self.has_blocking_error()
            && self.item_failures.is_empty()
            && self.omitted_item_failures == 0
            && !self.has_source_drift
            && !self.can_discard
    }

    pub const fn needs_attention(&self) -> bool {
        !self.attention.is_empty()
            || self.has_output_cleanup_error()
            || (matches!(
                self.state,
                ReceiveTransferState::Failed | ReceiveTransferState::Partial
            ) && !self.is_quietly_share_stopped())
            || self.is_fault_paused()
            || (matches!(self.state, ReceiveTransferState::Paused)
                && !self.item_failures.is_empty())
    }

    /// True when a Transfers list row should display a live or paused progress bar.
    /// Uncontinuable transfers (`ShareStopped`, `SourceChanged`) can never resume,
    /// so they never present a frozen/paused bar.
    pub const fn shows_row_progress_bar(&self) -> bool {
        self.is_active()
            || (matches!(self.state, ReceiveTransferState::Paused)
                && !self.continuation.cannot_continue_on_link())
    }

    pub const fn has_details(&self) -> bool {
        !self.item_failures.is_empty()
            || self.omitted_item_failures > 0
            || self.name_adjustments_count > 0
            || self.source_omitted_entries > 0
            || self.destination_adjusted
            || self.has_source_drift
            || matches!(self.continuation, ReceiveContinuation::SourceChanged)
            || self.error.is_some()
            || self.cleanup_error.is_some()
            || !self.attention.is_empty()
    }

    pub fn has_file_recovery(&self) -> bool {
        self.item_failures
            .iter()
            .any(|item| item.review_target.is_some())
    }

    pub fn has_checkpoint_conflict(&self) -> bool {
        self.item_failures.iter().any(|item| {
            matches!(
                item.kind.as_str(),
                "revision-conflict" | "checkpoint-invalid" | "owned-object-unknown"
            )
        }) || self
            .error
            .as_ref()
            .and_then(|error| error.engine_code.as_deref())
            .is_some_and(|code| {
                matches!(
                    code,
                    "checkpoint_revision_conflict" | "checkpoint_invalid" | "owned_object_unknown"
                )
            })
    }

    pub fn recovery_intent(&self) -> ReceiveRecoveryIntent {
        if self.is_active()
            || self.external_running
            || self.state == ReceiveTransferState::Completed
            || !self.attention.is_empty()
            || self.continuation.cannot_continue_on_link()
        {
            return ReceiveRecoveryIntent::None;
        }
        if self.can_resume && self.has_file_recovery() {
            return ReceiveRecoveryIntent::ReviewFiles;
        }
        if self.can_resume
            && self.can_redownload
            && (self.has_source_drift || self.has_checkpoint_conflict())
        {
            return ReceiveRecoveryIntent::RetryOrRedownload;
        }
        if self.can_resume {
            return if self.state == ReceiveTransferState::Paused && !self.has_checkpoint_conflict()
            {
                ReceiveRecoveryIntent::Resume
            } else {
                ReceiveRecoveryIntent::Retry
            };
        }
        if self.continuation.needs_reopen() {
            return ReceiveRecoveryIntent::OpenLink;
        }
        if self.can_redownload {
            return ReceiveRecoveryIntent::Redownload;
        }
        ReceiveRecoveryIntent::None
    }

    pub fn reveal_target(&self) -> &str {
        if self.destination.is_empty() {
            &self.destination_root
        } else {
            &self.destination
        }
    }

    #[allow(clippy::cast_precision_loss, clippy::cast_possible_truncation)]
    pub fn progress_fraction(&self) -> Option<f32> {
        if self.state == ReceiveTransferState::Completed {
            return Some(1.0);
        }
        // Uncontinuable transfers (ShareStopped, SourceChanged) can no longer
        // advance toward completion; suppress percentages and bar fills so
        // retired checkpoints never animate backward or display a dead 0%.
        if self.continuation.cannot_continue_on_link() {
            return None;
        }
        // Progressive folder discovery grows discovered_bytes as subdirectories
        // are scanned; suppress percentages until the total is settled so the
        // bar and ETA never jump backwards.
        if !self.discovery_complete || self.discovered_bytes == 0 {
            return None;
        }
        let ratio = (self.completed_bytes as f64 / self.discovered_bytes as f64).clamp(0.0, 1.0);
        Some(ratio as f32)
    }
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub enum ReceiveSelection {
    All,
    Paths(Vec<String>),
    Nodes {
        default_selected: bool,
        include_directory_ids: Vec<String>,
        include_file_ids: Vec<String>,
        exclude_directory_ids: Vec<String>,
        exclude_file_ids: Vec<String>,
    },
}

impl ReceiveSelection {
    pub const fn mode_name(&self) -> &'static str {
        match self {
            Self::All => "all",
            Self::Paths(_) => "paths",
            Self::Nodes { .. } => "nodes",
        }
    }
}

#[derive(Clone, Debug)]
pub struct ReceiveOpenInput {
    pub url: String,
    pub separate_key: Option<String>,
    pub connectivity: ReceiveConnectivity,
}

#[derive(Clone, Debug, Default)]
pub struct ReceiveBrowseInput {
    pub session_id: String,
    pub directory_id: Option<String>,
    pub name: Option<String>,
    pub breadcrumb_index: Option<usize>,
    pub page_index: u32,
    pub force_refresh: bool,
    pub retry: bool,
}

#[derive(Clone, Debug)]
pub struct ReceiveDownloadInput {
    pub session_id: String,
    pub destination: String,
    pub selection: ReceiveSelection,
    pub display_name: Option<String>,
    pub display_kind: Option<ReceiveTransferKind>,
    pub connectivity: Option<ReceiveConnectivity>,
}

#[derive(Default, Serialize)]
pub struct ReceiveWireInput {
    #[serde(skip_serializing_if = "String::is_empty")]
    pub url: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub separate_key: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub connectivity: Option<ReceiveConnectivity>,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub session_id: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub directory_id: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub name: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub breadcrumb_index: Option<usize>,
    #[serde(skip_serializing_if = "is_zero_u32")]
    pub page_index: u32,
    #[serde(skip_serializing_if = "std::ops::Not::not")]
    pub force_refresh: bool,
    #[serde(skip_serializing_if = "std::ops::Not::not")]
    pub retry: bool,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub destination: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub selection_mode: String,
    #[serde(skip_serializing_if = "std::ops::Not::not")]
    pub default_selected: bool,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub paths: Vec<String>,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub include_directory_ids: Vec<String>,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub include_file_ids: Vec<String>,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub exclude_directory_ids: Vec<String>,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub exclude_file_ids: Vec<String>,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub display_name: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub display_kind: Option<ReceiveTransferKind>,
}

#[allow(clippy::trivially_copy_pass_by_ref)]
const fn is_zero_u32(value: &u32) -> bool {
    *value == 0
}
