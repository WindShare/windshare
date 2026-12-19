use crate::{Command, Controller, Failure, ModelDraft};
use std::{
    collections::VecDeque,
    hash::{DefaultHasher, Hash, Hasher},
    sync::Arc,
};

#[derive(Clone, Copy, Debug, PartialEq, Eq, PartialOrd, Ord)]
pub enum RefreshSource {
    Preferences,
    AccountSelection,
    AccountView,
    RetainedRequest,
    RetainedScan,
}

impl RefreshSource {
    pub const fn is_retained(self) -> bool {
        matches!(self, Self::RetainedRequest | Self::RetainedScan)
    }
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub enum HostAction {
    RetryAccountSelection,
    Stop(String),
    Cancel(String),
    ResumeShare(String),
    UseSavedSettings(String),
    SwitchRelay(String),
    Browse(String),
    DismissPageError(String),
    CloseSession,
    Download {
        operation_id: String,
        session_id: String,
        selection: u64,
    },
    Pause(String),
    ResumeDownload(String),
    Redownload(String),
    Discard(String),
    DismissTransfer(String),
    ClearCompleted,
}

impl HostAction {
    pub fn same_workflow(&self, other: &Self) -> bool {
        match (self, other) {
            // A new download gets a fresh operation ID even when retrying the same selection.
            (
                Self::Download {
                    session_id,
                    selection,
                    ..
                },
                Self::Download {
                    session_id: other_session,
                    selection: other_selection,
                    ..
                },
            ) => session_id == other_session && selection == other_selection,
            _ => self == other,
        }
    }
}

/// Acknowledgement describes what the host accepted. Completion belongs to the task snapshot.
#[derive(Debug, PartialEq, Eq)]
pub enum ActionAck {
    Accepted,
    Download { transfer_id: String },
}

#[derive(Debug, PartialEq, Eq)]
pub struct ActionEvent {
    pub sequence: u64,
    pub action: HostAction,
    pub result: Result<ActionAck, Box<Failure>>,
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

    /// A transfer can have a different ID from the command when the host reuses an existing row.
    pub fn accepted_downloads_since(&self, previous: &Self) -> impl Iterator<Item = (&str, &str)> {
        self.since(previous)
            .filter_map(|event| match (&event.action, &event.result) {
                (
                    HostAction::Download { session_id, .. },
                    Ok(ActionAck::Download { transfer_id }),
                ) => Some((session_id.as_str(), transfer_id.as_str())),
                _ => None,
            })
    }

    fn push(&mut self, action: HostAction, result: Result<ActionAck, Box<Failure>>) {
        let sequence = self.sequence() + 1;
        let events = Arc::make_mut(&mut self.0);
        if events.len() == Self::CAPACITY {
            events.pop_front();
        }
        if let Err(error) = &result {
            tracing::warn!(event = "desktop.command_rejected", sequence, ?action, code = %error.code);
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
            Self::Stop { operation_id, .. } => Action(HostAction::Stop(operation_id.clone())),
            Self::Cancel { operation_id } => Action(HostAction::Cancel(operation_id.clone())),
            Self::Resume { operation_id } => Action(HostAction::ResumeShare(operation_id.clone())),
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
                    selection: selection.finish(),
                })
            }
            Self::ReceivePause { operation_id } => Action(HostAction::Pause(operation_id.clone())),
            Self::ReceiveResume { operation_id, .. } => {
                Action(HostAction::ResumeDownload(operation_id.clone()))
            }
            Self::ReceiveRedownload { operation_id, .. } => {
                Action(HostAction::Redownload(operation_id.clone()))
            }
            Self::ReceiveDiscard { operation_id, .. } => {
                Action(HostAction::Discard(operation_id.clone()))
            }
            Self::ReceiveDismiss { operation_id } => {
                Action(HostAction::DismissTransfer(operation_id.clone()))
            }
            Self::ReceiveClearCompleted => Action(HostAction::ClearCompleted),
            Self::Account { .. }
            | Self::RedeemSupershareCode { .. }
            | Self::Configure { .. }
            | Self::GuestSetup { .. }
            | Self::CancelSetup { .. }
            | Self::Create { .. }
            | Self::Repeat { .. }
            | Self::ReceiveOpen { .. }
            | Self::ReceiveConflictPage { .. }
            | Self::SetSenderTrace { .. } => Dedicated,
        }
    }
}

impl ModelDraft<'_> {
    pub(crate) fn settle_feedback(
        &mut self,
        route: FeedbackRoute,
        result: Result<ActionAck, Box<Failure>>,
    ) {
        match route {
            FeedbackRoute::Action(action) => {
                let model = self.write();
                if action == HostAction::RetryAccountSelection && result.is_ok() {
                    model
                        .refresh_failures
                        .remove(&RefreshSource::AccountSelection);
                }
                model.action_events.push(action, result);
            }
            FeedbackRoute::Refresh(source) => {
                let error = result.err();
                if self.read().refresh_failures.get(&source) != error.as_deref() {
                    tracing::debug!(event = "desktop.refresh_status_changed", session_id = ?self.read().session_id,
                        ?source, code = ?error.as_ref().map(|failure| &failure.code));
                    self.write()
                        .set_refresh_failure(source, error.map(|failure| *failure));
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
            draft.settle_feedback(
                command.feedback_route(),
                Err(Box::new(error.into_failure())),
            );
            reason
        })
    }
}
