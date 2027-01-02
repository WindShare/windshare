use crate::{Command, Controller, Failure, ModelDraft};
use std::{
    collections::VecDeque,
    hash::{DefaultHasher, Hash, Hasher},
    sync::Arc,
};

mod refresh;
mod transitions;
pub use refresh::{RefreshFailure, RefreshFailureId, RefreshFailures, RefreshSource};
pub use transitions::{DownloadNotice, ReceiveChange, ReceiveTransitions};

/// A one-item checkbox selection and a quick download can have identical
/// wire payloads. Only the first belongs to an editable selection.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum DownloadOrigin {
    Direct,
    Checked { revision: u64 },
}

/// A task can be resumed while an unrelated share is open. Only the
/// initiating view knows which receive session (if any) owns its feedback.
#[derive(Clone, Debug, PartialEq, Eq)]
pub enum LaunchContext {
    Receive { session_id: String },
    Transfers,
}

#[derive(Clone, Debug, PartialEq, Eq, serde::Serialize)]
pub struct TransferLaunch {
    #[serde(rename = "operation_id")]
    pub transfer_id: String,
    #[serde(skip)]
    pub context: LaunchContext,
}

impl TransferLaunch {
    pub fn from_transfers(transfer_id: &str) -> Self {
        Self {
            transfer_id: transfer_id.into(),
            context: LaunchContext::Transfers,
        }
    }

    pub fn from_receive(transfer_id: &str, session_id: &str) -> Self {
        Self {
            transfer_id: transfer_id.into(),
            context: LaunchContext::Receive {
                session_id: session_id.into(),
            },
        }
    }
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub enum HostAction {
    RetryAccountSelection,
    Stop(String),
    ExtendIdleTimeout(String),
    Cancel(String),
    ResumeShare(String),
    UseSavedSettings(String),
    SwitchRelay(String),
    ConfirmConsole(String),
    Browse(String),
    DismissPageError(String),
    CloseSession,
    Download {
        operation_id: String,
        session_id: String,
        selection_fingerprint: u64,
        origin: DownloadOrigin,
    },
    Pause(String),
    ResumeDownload(TransferLaunch),
    Redownload(TransferLaunch),
    Discard(String),
    DismissTransfer(String),
    ClearCompleted,
}

impl HostAction {
    pub fn download_session(&self) -> Option<&str> {
        match self {
            Self::Download { session_id, .. } => Some(session_id),
            Self::ResumeDownload(launch) | Self::Redownload(launch) => match &launch.context {
                LaunchContext::Receive { session_id } => Some(session_id),
                LaunchContext::Transfers => None,
            },
            _ => None,
        }
    }

    pub fn transfer_id(&self) -> Option<&str> {
        match self {
            Self::Pause(id) | Self::Discard(id) | Self::DismissTransfer(id) => Some(id),
            Self::ResumeDownload(launch) | Self::Redownload(launch) => Some(&launch.transfer_id),
            _ => None,
        }
    }

    pub fn same_workflow(&self, other: &Self) -> bool {
        match (self, other) {
            // A new download gets a fresh operation ID even when retrying the same selection.
            (
                Self::Download {
                    session_id,
                    selection_fingerprint,
                    ..
                },
                Self::Download {
                    session_id: other_session,
                    selection_fingerprint: other_selection,
                    ..
                },
            ) => session_id == other_session && selection_fingerprint == other_selection,
            _ => self == other,
        }
    }
}

/// Acknowledgement describes what the host accepted. Completion belongs to the task snapshot.
#[derive(Debug, PartialEq, Eq)]
pub enum ActionAck {
    Accepted,
    /// A conditional discard can prompt after its initial admission.
    Redownload {
        request_id: String,
    },
    Download {
        /// Local launch awaiting this receipt, even if the host reused another row.
        pending_id: u64,
        transfer_id: String,
    },
}

/// The matching row can outlive the browser that requested the download.
/// Revision prevents an older inventory from certifying the row is gone.
#[derive(Clone, Debug, PartialEq, Eq, serde::Deserialize)]
pub struct ReceiveBlocker {
    #[serde(default)]
    pub receive_operation_id: String,
    pub transfer_id: String,
    pub started_attempt: u64,
    pub revision: u64,
}

#[derive(Debug, PartialEq, Eq)]
pub struct ActionRejection {
    pub failure: Box<Failure>,
    pub blocker: Option<ReceiveBlocker>,
}

impl ActionRejection {
    pub fn new(failure: Failure, blocker: Option<ReceiveBlocker>) -> Self {
        Self {
            failure: Box::new(failure),
            blocker,
        }
    }
}

impl ReceiveBlocker {
    // A queue refusal never reaches the host. Bind it before the observer
    // can coalesce this event with a later, successful restart.
    fn local(route: &FeedbackRoute, model: &crate::Model) -> Option<Self> {
        let id = match route {
            FeedbackRoute::Action(
                HostAction::ResumeDownload(launch) | HostAction::Redownload(launch),
            ) => &launch.transfer_id,
            FeedbackRoute::Action(HostAction::Discard(id)) => id,
            _ => return None,
        };
        let row = model.receives.iter().find(|row| row.operation_id == *id)?;
        Some(Self {
            transfer_id: id.clone(),
            receive_operation_id: row.receive_operation_id.clone(),
            started_attempt: row.started_attempt,
            revision: model.revision,
        })
    }
}

#[derive(Debug, PartialEq, Eq)]
pub struct ActionEvent {
    pub sequence: u64,
    pub action: HostAction,
    pub result: Result<ActionAck, ActionRejection>,
}

/// Each observer reads from its own previous immutable snapshot. A coalesced
/// wakeup can cover several replies, including identical failures on retries.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct ActionEvents(Arc<VecDeque<Arc<ActionEvent>>>);

impl ActionEvents {
    /// Covers both outstanding replies and a full queue of local commands.
    pub const CAPACITY: usize = crate::COMMAND_QUEUE_CAPACITY + crate::connection::MAX_PENDING;

    pub fn sequence(&self) -> u64 {
        self.latest().map_or(0, |event| event.sequence)
    }

    pub fn latest(&self) -> Option<&ActionEvent> {
        self.0.back().map(AsRef::as_ref)
    }

    pub fn since(&self, previous: &Self) -> impl Iterator<Item = &ActionEvent> {
        let last = previous.sequence();
        let start = if last == self.sequence() {
            self.0.len()
        } else {
            self.0.partition_point(|event| event.sequence <= last)
        };
        self.0.iter().skip(start).map(AsRef::as_ref)
    }

    pub fn redownload_launch(&self, request_id: &str, transfer_id: &str) -> TransferLaunch {
        // A replayed prompt may outlive its receipt. Fall back to the task
        // instead of attributing it to whichever share happens to be open.
        self.0
            .iter()
            .rev()
            .find_map(|event| match (&event.action, &event.result) {
                (HostAction::Redownload(launch), Ok(ActionAck::Redownload { request_id: id }))
                    if id == request_id && launch.transfer_id == transfer_id =>
                {
                    Some(launch.clone())
                }
                _ => None,
            })
            .unwrap_or_else(|| TransferLaunch::from_transfers(transfer_id))
    }

    /// A transfer can have a different ID from the command when the host reuses an existing row.
    pub fn accepted_downloads_since(&self, previous: &Self) -> impl Iterator<Item = (&str, &str)> {
        self.download_receipts_since(previous)
            .map(|(session, transfer, _)| (session, transfer))
    }

    fn download_receipts_since(&self, previous: &Self) -> impl Iterator<Item = (&str, &str, u64)> {
        self.since(previous)
            .filter_map(|event| match (&event.action, &event.result) {
                (
                    HostAction::Download { session_id, .. },
                    Ok(ActionAck::Download {
                        transfer_id,
                        pending_id,
                    }),
                ) => Some((session_id.as_str(), transfer_id.as_str(), *pending_id)),
                _ => None,
            })
    }

    fn push(&mut self, action: HostAction, result: Result<ActionAck, ActionRejection>) {
        let sequence = self.sequence() + 1;
        let events = Arc::make_mut(&mut self.0);
        if events.len() == Self::CAPACITY {
            events.pop_front();
        }
        if let Err(error) = &result {
            let blocker = error.blocker.as_ref();
            tracing::warn!(
                event = "desktop.command_rejected",
                sequence,
                ?action,
                code = %error.failure.code,
                transfer_id = blocker.map(|b| b.transfer_id.as_str()),
                started_attempt = blocker.map(|b| b.started_attempt),
                revision = blocker.map(|b| b.revision),
            );
        }
        events.push_back(Arc::new(ActionEvent {
            sequence,
            action,
            result,
        }));
    }
}

pub enum FeedbackRoute {
    Action(HostAction),
    Refresh(RefreshSource),
    Dedicated,
}

impl Command {
    /// Route both local refusals and host replies by intent. Never retain
    /// credentials, URLs, or the potentially large selection in a UI event.
    pub(crate) fn feedback_route(&self) -> FeedbackRoute {
        use FeedbackRoute::{Action, Dedicated, Refresh};
        match self {
            Self::Preferences => Refresh(RefreshSource::Preferences),
            Self::ReloadAccountSelection { origin } => match origin {
                crate::request::ReloadOrigin::Automatic => Refresh(RefreshSource::AccountSelection),
                crate::request::ReloadOrigin::UserRetry => {
                    Action(HostAction::RetryAccountSelection)
                }
            },
            Self::SetAccountView { .. } => Refresh(RefreshSource::AccountView),
            Self::ReceiveRefreshRetained { .. } => Refresh(RefreshSource::RetainedRequest),
            Self::ExtendIdleTimeout { operation_id, .. } => {
                Action(HostAction::ExtendIdleTimeout(operation_id.clone()))
            }
            Self::Stop { operation_id, .. } => Action(HostAction::Stop(operation_id.clone())),
            Self::Cancel { operation_id } => Action(HostAction::Cancel(operation_id.clone())),
            Self::Resume { operation_id } => Action(HostAction::ResumeShare(operation_id.clone())),
            Self::ConfirmConsole { setup_id } => {
                Action(HostAction::ConfirmConsole(setup_id.clone()))
            }
            Self::UseSavedSettings { operation_id } => {
                Action(HostAction::UseSavedSettings(operation_id.clone()))
            }
            Self::SwitchRelay { operation_id, .. } => {
                Action(HostAction::SwitchRelay(operation_id.clone()))
            }
            Self::ReceiveBrowse { receive } => {
                Action(HostAction::Browse(receive.session_id.clone()))
            }
            Self::ReceiveDismissPageError { receive } => {
                Action(HostAction::DismissPageError(receive.session_id.clone()))
            }
            Self::ReceiveCloseSession => Action(HostAction::CloseSession),
            Self::ReceiveDownload {
                operation_id,
                origin,
                receive,
                ..
            } => {
                let mut selection = DefaultHasher::new();
                (
                    &receive.selection_mode,
                    receive.default_selected,
                    &receive.paths,
                    &receive.include_directory_ids,
                    &receive.include_file_ids,
                    &receive.exclude_directory_ids,
                    &receive.exclude_file_ids,
                )
                    .hash(&mut selection);
                Action(HostAction::Download {
                    operation_id: operation_id.clone(),
                    session_id: receive.session_id.clone(),
                    selection_fingerprint: selection.finish(),
                    origin: *origin,
                })
            }
            Self::ReceivePause { operation_id } => Action(HostAction::Pause(operation_id.clone())),
            Self::ReceiveResume { launch, .. } => {
                Action(HostAction::ResumeDownload(launch.clone()))
            }
            Self::ReceiveRedownload { launch, .. } => {
                Action(HostAction::Redownload(launch.clone()))
            }
            Self::ReceiveDiscard { operation_id, .. } => {
                Action(HostAction::Discard(operation_id.clone()))
            }
            Self::ReceiveDismiss { operation_id } => {
                Action(HostAction::DismissTransfer(operation_id.clone()))
            }
            Self::ReceiveClearCompleted => Action(HostAction::ClearCompleted),
            Self::Account { .. }
            | Self::Pickup { .. }
            | Self::RedeemSupershareCode { .. }
            | Self::Configure { .. }
            | Self::GuestSetup { .. }
            | Self::CancelSetup { .. }
            | Self::Create { .. }
            | Self::Repeat { .. }
            | Self::ReceiveOpen { .. }
            | Self::ReceiveRetrySession { .. }
            | Self::RelayRecovery { .. }
            | Self::RetryRelayRevocations { .. }
            | Self::ReceiveConflictPage { .. }
            | Self::SetSenderTrace { .. } => Dedicated,
        }
    }
}

impl ModelDraft<'_> {
    pub(crate) fn settle_feedback(
        &mut self,
        route: FeedbackRoute,
        result: Result<ActionAck, ActionRejection>,
    ) {
        match route {
            FeedbackRoute::Action(action) => {
                let model = self.write();
                if action == HostAction::RetryAccountSelection && result.is_ok() {
                    model
                        .refresh_failures
                        .update(RefreshSource::AccountSelection, None);
                }
                model.action_events.push(action, result);
            }
            FeedbackRoute::Refresh(source) => {
                let error = result.err().map(|rejection| rejection.failure);
                if self.read().refresh_failures.get(&source) != error.as_deref() {
                    tracing::debug!(event = "desktop.refresh_status_changed", session_id = ?self.read().session_id,
                        ?source, code = ?error.as_ref().map(|failure| &failure.code));
                    self.write()
                        .refresh_failures
                        .update(source, error.map(|failure| *failure));
                }
            }
            FeedbackRoute::Dedicated => {}
        }
    }
}

impl Controller {
    pub(crate) fn enqueue_tracked(
        &self,
        draft: &mut ModelDraft<'_>,
        command: Command,
    ) -> Result<(), &'static str> {
        self.enqueue_or_reject(command, |command, error| {
            let reason = error.reason();
            let route = command.feedback_route();
            let blocker = ReceiveBlocker::local(&route, draft.read());
            let rejection = ActionRejection::new(error.into_failure(), blocker);
            draft.settle_feedback(route, Err(rejection));
            reason
        })
    }
}
