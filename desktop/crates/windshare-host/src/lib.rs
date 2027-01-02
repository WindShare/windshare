mod abi;
pub use abi::HostFailure;
mod account;
pub use account::{
    AccountAction, AccountAttempt, AccountCommand, AccountConnectionIssue, AccountEffect,
    AccountFailure, AccountFailureCode, AccountIssue, AccountOutcome, AccountProfile,
    AccountRecovery, AccountRequest, AccountResponseIssue, AccountSelection, AccountState,
    AccountStatus, AccountStorageFailure, AccountSubmissionError, AccountView, Allowance,
    EmailCodeDelivery, Nickname, PendingProfileReview, SelectedDevice,
};
mod admission;
pub use admission::{AdmissionError, RepeatError};
pub use windshare_activation::SelectionError;
mod config_failure;
mod connection;
mod feedback;
pub use feedback::{
    ActionAck, ActionEvent, ActionEvents, ActionRejection, DownloadNotice, DownloadOrigin,
    HostAction, LaunchContext, ReceiveBlocker, ReceiveChange, ReceiveTransitions, RefreshFailure,
    RefreshFailureId, RefreshFailures, RefreshSource, TransferLaunch,
};
mod model;
mod pickup;
pub use pickup::{
    Delivery, Pickup, PickupAction, PickupCode, PickupEntry, PickupInputKind, PickupMode,
    PickupPhase, PickupProblem, PickupReply, RepeatAccess,
};
mod preview;
mod receive;
pub use receive::{ReceiveOpenInput, ReceiveOpenRequest};
mod request;
pub use request::{ConflictPageRequest, InstallationDecision, RelayAccess};
mod setup;
mod supershare;
pub use config_failure::{
    ConfigAccessOp, ConfigFailure, ConfigFailureKind, ConfigFailureReason, ConfigPathOrigin,
};
pub use model::{RelayAlternatives, ShareAuthorization};
pub use setup::{
    ApprovalLimit, DeviceApproval, InstallationOffer, PendingRelay, PreferenceEdit, RelayMode,
    RelayOperation, RelayPreferences, RelayRecovery, SavedRelay, ServiceLogin, Setup, SetupContext,
    SetupRequest, SetupRequestKind, SetupSettlement, SetupStep,
};
pub use supershare::{RedemptionStatus, SuperSharePlan, SuperShareRedemption, SuperShareRequest};

#[cfg(test)]
#[path = "../build_go_target.rs"]
mod build_go_target;
#[cfg(test)]
#[path = "../build_go_target_tests.rs"]
mod build_go_target_tests;
#[cfg(test)]
#[path = "../build_overlay.rs"]
mod build_overlay;
#[cfg(test)]
#[path = "../build_overlay_tests.rs"]
mod build_overlay_tests;
#[cfg(test)]
#[path = "lifecycle_tests.rs"]
mod lifecycle_tests;
#[cfg(test)]
#[path = "controller_tests.rs"]
mod tests;

/// Checks the packaged C ABI, authenticated control socket, and joined shutdown.
/// # Errors
/// Returns a build, ABI, socket, or engine shutdown failure.
pub fn check_host() -> anyhow::Result<()> {
    connection::check_host()
}

pub use model::{
    BlockingReason, BrowseLoading, CollisionMembers, Completion, ConflictPages, Connection,
    CreationBlock, DiscardIntent, DiscardPrompt, Failure, Model, Operation, OperationState,
    Outcome, PendingReceiveStart, PendingReceiveTarget, ProxyProblem, ReceiveBreadcrumb,
    ReceiveBrowseInput, ReceiveCheckpointProgress, ReceiveCleanupScope, ReceiveConnectivity,
    ReceiveContentPath, ReceiveContinuation, ReceiveDownloadInput, ReceiveEntry, ReceiveEntryKind,
    ReceiveItemFailure, ReceivePageError, ReceiveRecoveryIntent, ReceiveReviewTarget,
    ReceiveSelection, ReceiveSession, ReceiveSessionState, ReceiveTransfer, ReceiveTransferKind,
    ReceiveTransferState, RecoveryAction, RelayAvailability, RelayStatus, SelectedRoot, Selection,
    SelectionCollision, SenderTrace, SenderTraceChange, SetupConnectionProblem, Share, ShareIdle,
    ShareState, SiblingConflictKind, Snapshot, SourceInvalidName, SourceOmission,
    SourceOmissionCause, SourceOmissionReason, SourceOmissions, StopReason, UnfinishedWork,
};
pub use preview::{
    PreviewCancelToken, ReceivePreviewData, ReceivePreviewError, ReceivePreviewImageFormat,
    ReceivePreviewMode, ReceivePreviewRequest,
};

use request::{Command, CommandValidationError};
use std::{
    sync::{
        Arc, Mutex,
        atomic::{AtomicBool, AtomicU64, Ordering},
        mpsc::{self, SyncSender},
    },
    thread::{self, JoinHandle},
};

const COMMAND_QUEUE_CAPACITY: usize = 32;
const MAXIMUM_OPERATIONS: usize = 1024;

struct Shared {
    model: Mutex<Arc<Model>>,
    endpoint: Mutex<Option<abi::Endpoint>>,
    closing: AtomicBool,
    account_view_visible: AtomicBool,
    updates: async_channel::Sender<()>,
    wake: polling::Poller,
}

/// Defers copy-on-write cloning until a state transition actually mutates the model.
struct ModelDraft<'a> {
    slot: &'a mut Arc<Model>,
    dirty: bool,
}

impl ModelDraft<'_> {
    fn read(&self) -> &Model {
        self.slot
    }

    fn write(&mut self) -> &mut Model {
        self.dirty = true;
        Arc::make_mut(self.slot)
    }

    fn set_connection(&mut self, connection: Connection) {
        if self.read().connection != connection {
            let model = self.write();
            if matches!(connection, Connection::Closed(_)) {
                model.supershare_request.close();
                model.pending_receive_starts.clear();
                if model.receive_open_request.close() {
                    tracing::debug!(
                        event = "desktop.receive_open_closed_while_pending",
                        session_id = ?model.session_id,
                    );
                }
            }
            model.connection = connection;
        }
    }
}

impl Shared {
    fn update(&self, change: impl FnOnce(&mut ModelDraft<'_>)) {
        let mut slot = self.model.lock().expect("model lock");
        let mut draft = ModelDraft {
            slot: &mut slot,
            dirty: false,
        };
        change(&mut draft);
        let dirty = draft.dirty;
        drop(slot);
        if dirty {
            let _ = self.updates.try_send(());
        }
    }

    fn notify(&self) {
        let _ = self.updates.try_send(());
        let _ = self.wake.notify();
    }
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum StopKind {
    /// Stopping a share that has already published a live link.
    Stop,
    /// Cancelling a share before it reaches `ShareState::Sharing`.
    Cancel,
}

impl StopKind {
    pub const fn is_cancel(self) -> bool {
        matches!(self, Self::Cancel)
    }

    pub const fn is_stop(self) -> bool {
        matches!(self, Self::Stop)
    }
}

#[must_use]
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum StopOutcome {
    /// The stop or cancel command was queued and the local stop fence installed.
    Queued(StopKind),
    /// The operation is unknown, rejected, already stopping, or already finished.
    AlreadyEnded,
    /// The command could not be queued (closing, queue full, or disconnected).
    Failed,
}

fn stop_plan(model: &Model, operation_id: &str) -> Option<(StopKind, Option<String>, Command)> {
    if model.is_operation_ended(operation_id) {
        return None;
    }
    let operation = model.operations.iter().find(|op| op.id == operation_id)?;
    match &operation.state {
        OperationState::Submitting => Some((
            StopKind::Cancel,
            None,
            Command::Cancel {
                operation_id: operation_id.into(),
            },
        )),
        OperationState::Rejected(_) => None,
        OperationState::Accepted(share) => match &share.state {
            ShareState::Sharing { task_id, .. } => Some((
                StopKind::Stop,
                Some(task_id.clone()),
                Command::Stop {
                    operation_id: operation_id.into(),
                    task_id: task_id.clone(),
                },
            )),
            ShareState::Stopping { .. } | ShareState::Finished { .. } => None,
            ShareState::AwaitingAuthorization { .. }
            | ShareState::AwaitingConfiguration { .. }
            | ShareState::AwaitingNetwork { .. }
            | ShareState::Admitting
            | ShareState::Preparing { .. } => Some((
                StopKind::Cancel,
                None,
                Command::Cancel {
                    operation_id: operation_id.into(),
                },
            )),
        },
    }
}

pub(crate) enum EnqueueError {
    Closing,
    Invalid(CommandValidationError),
    QueueFull,
    ChannelClosed,
}

impl EnqueueError {
    pub(crate) const fn reason(&self) -> &'static str {
        match self {
            Self::Closing => "closing",
            Self::Invalid(CommandValidationError::RequestTooLarge) => {
                Failure::CODE_REQUEST_TOO_LARGE
            }
            Self::Invalid(_) => "invalid_request",
            Self::QueueFull => "queue_full",
            Self::ChannelClosed => "channel_closed",
        }
    }

    pub(crate) fn into_failure(self) -> Failure {
        match self {
            Self::Closing => Failure::from("WindShare is closing".to_owned()),
            Self::Invalid(error) => error.into_failure(),
            Self::QueueFull => Failure::new(
                Failure::CODE_QUEUE_FULL,
                "WindShare is busy. Try again shortly.",
            ),
            Self::ChannelClosed => Failure::new(
                Failure::CODE_HOST_UNAVAILABLE,
                "The WindShare engine is unavailable.",
            ),
        }
    }
}

#[derive(Clone)]
pub struct Controller {
    shared: Arc<Shared>,
    commands: SyncSender<Command>,
    sequence: Arc<AtomicU64>,
    worker: Arc<Mutex<Option<JoinHandle<()>>>>,
    updates: async_channel::Receiver<()>,
}

impl Controller {
    /// Starts one application worker without creating a share.
    /// # Errors
    /// Returns the OS error if the worker thread cannot be created.
    /// # Panics
    /// The worker panics if its application model mutex is poisoned.
    pub fn start() -> std::io::Result<Self> {
        let (updates, receiver_updates) = async_channel::bounded(1);
        let shared = Arc::new(Shared {
            model: Mutex::new(Arc::new(Model::default())),
            endpoint: Mutex::new(None),
            closing: AtomicBool::new(false),
            account_view_visible: AtomicBool::new(false),
            updates,
            wake: polling::Poller::new()?,
        });
        let (commands, receiver) = mpsc::sync_channel(COMMAND_QUEUE_CAPACITY);
        let state = shared.clone();
        let worker = thread::Builder::new()
            .name("windshare-host".into())
            .spawn(move || {
                let result = connection::run(&state, &receiver);
                state.update(|draft| draft.set_connection(Connection::Closed(result)));
            })?;
        Ok(Self {
            shared,
            commands,
            sequence: Arc::new(AtomicU64::new(0)),
            worker: Arc::new(Mutex::new(Some(worker))),
            updates: receiver_updates,
        })
    }

    /// Returns a shared immutable snapshot of the current host model.
    /// # Panics
    /// Panics if the application model mutex is poisoned.
    pub fn model(&self) -> Arc<Model> {
        Arc::clone(&self.shared.model.lock().expect("model lock"))
    }

    /// Coalesced model invalidation for the GUI executor. Subscribe before reading.
    pub async fn changed(&self) {
        let _ = self.updates.recv().await;
    }

    pub(crate) fn enqueue_command(&self, command: Command) -> Result<(), EnqueueError> {
        self.enqueue_or_reject(command, |_, error| error)
    }

    // The full command is only needed to classify local failures. Avoid
    // cloning IDs or inspecting large download selections on successful enqueue.
    fn enqueue_or_reject<E>(
        &self,
        command: Command,
        reject: impl FnOnce(&Command, EnqueueError) -> E,
    ) -> Result<(), E> {
        if self.shared.closing.load(Ordering::Acquire) {
            return Err(reject(&command, EnqueueError::Closing));
        }
        if let Err(error) = command.validate() {
            return Err(reject(&command, EnqueueError::Invalid(error)));
        }
        self.commands
            .try_send(command)
            .map_err(|error| match error {
                mpsc::TrySendError::Full(command) => reject(&command, EnqueueError::QueueFull),
                mpsc::TrySendError::Disconnected(command) => {
                    reject(&command, EnqueueError::ChannelClosed)
                }
            })
    }

    fn command(&self, command: Command) -> bool {
        let mut queued = false;
        self.shared.update(|draft| {
            queued = self.enqueue_tracked(draft, command).is_ok();
        });
        if queued {
            let _ = self.shared.wake.notify();
        }
        queued
    }

    fn next_sequence(&self) -> u64 {
        self.sequence.fetch_add(1, Ordering::Relaxed) + 1
    }

    fn operation_id(&self, kind: &str) -> String {
        let sequence = self.next_sequence();
        format!("{kind}:{sequence}")
    }

    pub fn reload_account_selection(&self) {
        self.command(Command::ReloadAccountSelection {
            origin: request::ReloadOrigin::Automatic,
        });
    }

    pub fn retry_account_selection(&self) {
        self.command(Command::ReloadAccountSelection {
            origin: request::ReloadOrigin::UserRetry,
        });
    }

    pub fn set_account_view_visible(&self, visible: bool) {
        // Avoid an atomic read-modify-write on steady-state renders while still
        // guaranteeing reconnects observe the latest visibility flag.
        if self.shared.account_view_visible.load(Ordering::Acquire) == visible {
            return;
        }
        if self
            .shared
            .account_view_visible
            .swap(visible, Ordering::AcqRel)
            != visible
        {
            let _ = self.shared.wake.notify();
        }
    }

    pub fn account(&self, account: AccountCommand) -> Option<String> {
        let id = self.operation_id("account");
        let action = account.kind();
        let mut queued = false;
        self.shared.update(|draft| {
            // Keep the model lock while recording the pending request so a fast
            // host reply cannot arrive before the UI observes the in-flight state.
            let next = match self.enqueue_command(Command::Account {
                operation_id: id.clone(),
                account,
            }) {
                Ok(()) => {
                    queued = true;
                    AccountRequest::Pending {
                        id: id.clone(),
                        action,
                    }
                }
                Err(error) => {
                    tracing::warn!(
                        event = "desktop.account_enqueue_failed",
                        session_id = ?draft.read().session_id,
                        operation_id = %id,
                        action = action.as_str(),
                        reason = error.reason(),
                    );
                    AccountRequest::Rejected {
                        id: id.clone(),
                        action,
                        error: error.into(),
                    }
                }
            };
            draft.write().account_request = next;
        });
        let _ = self.shared.wake.notify();
        queued.then_some(id)
    }

    /// Atomically stops or cancels an active share operation under the model lock.
    ///
    /// Inspects the authoritative model state to choose between `Command::Stop`
    /// (for a live `Sharing` task) and `Command::Cancel` (for earlier active
    /// phases), installs the local stop fence only when enqueue succeeds, and
    /// returns the typed outcome so callers never commit optimistic UI teardown
    /// on skipped or failed stops.
    pub fn stop_operation(&self, operation_id: &str) -> StopOutcome {
        let mut outcome = StopOutcome::AlreadyEnded;
        let mut wake = false;
        self.shared.update(|draft| {
            let model = draft.read();
            let Some((kind, task_id, command)) = stop_plan(model, operation_id) else {
                tracing::debug!(
                    event = "desktop.share_stop_ignored",
                    session_id = ?model.session_id,
                    operation_id = %operation_id,
                    locally_stopping = model.is_operation_stopping(operation_id),
                );
                return;
            };
            // Keep the model lock while recording the local stop fence so a fast
            // host reply or immediate window close observes the stopping intent.
            match self.enqueue_tracked(draft, command) {
                Ok(()) => {
                    wake = true;
                    draft.write().mark_operation_stopping(operation_id);
                    outcome = StopOutcome::Queued(kind);
                    tracing::info!(
                        event = match kind {
                            StopKind::Stop => "desktop.share_stop_queued",
                            StopKind::Cancel => "desktop.share_cancel_queued",
                        },
                        session_id = ?draft.read().session_id,
                        operation_id = %operation_id,
                        task_id = task_id.as_deref(),
                    );
                }
                Err(reason) => {
                    tracing::warn!(
                        event = "desktop.share_stop_enqueue_failed",
                        session_id = ?draft.read().session_id,
                        operation_id = %operation_id,
                        task_id = task_id.as_deref(),
                        ?kind,
                        reason,
                    );
                    outcome = StopOutcome::Failed;
                }
            }
        });
        if wake {
            let _ = self.shared.wake.notify();
        }
        outcome
    }

    pub fn extend_idle_timeout(&self, operation_id: &str, idle_hours: u8) {
        let mut queued = false;
        self.shared.update(|draft| {
            let model = draft.read();
            if model.is_operation_ended(operation_id) {
                return;
            }
            let Some(ShareState::Sharing {
                task_id,
                idle: Some(idle),
                ..
            }) = model
                .operations
                .iter()
                .find(|op| op.id == operation_id)
                .and_then(Operation::share)
                .map(|share| &share.state)
            else {
                return;
            };
            if idle.can_extend && idle_hours > idle.hours {
                let command = Command::ExtendIdleTimeout {
                    operation_id: operation_id.into(),
                    task_id: task_id.clone(),
                    idle_hours,
                };
                queued = self.enqueue_tracked(draft, command).is_ok();
            }
        });
        if queued {
            let _ = self.shared.wake.notify();
        }
    }

    pub fn refresh_preferences(&self) {
        self.command(Command::Preferences);
    }

    pub fn set_sender_trace(&self, enabled: bool) {
        self.shared.update(|draft| {
            let model = draft.read();
            if model.connection != Connection::Connected
                || model.sender_trace == SenderTrace::Unavailable
                || model.sender_trace_change == SenderTraceChange::Applying
                || enabled == (model.sender_trace == SenderTrace::On)
            {
                return;
            }
            // Keep the model lock until the pending state is installed so an
            // acknowledgement cannot arrive first and leave the control stuck.
            let next = match self.enqueue_command(Command::SetSenderTrace {
                sender_trace: enabled,
            }) {
                Ok(()) => SenderTraceChange::Applying,
                Err(error) => {
                    let failure = error.into_failure();
                    tracing::warn!(event = "desktop.sender_trace_queue_failed",
                        session_id = ?model.session_id, enabled, error = %failure.message);
                    SenderTraceChange::Failed
                }
            };
            if model.sender_trace_change != next {
                draft.write().sender_trace_change = next;
            }
        });
        let _ = self.shared.wake.notify();
    }

    pub fn edit_preference(&self, operation_id: &str, edit: PreferenceEdit) -> String {
        self.submit_setup(
            operation_id,
            request::SetupInput {
                preference: Some(edit),
                ..Default::default()
            },
        )
    }

    pub fn setup_relay(
        &self,
        operation_id: &str,
        relay_operation: RelayOperation,
        relay_url: String,
        access: RelayAccess,
    ) -> String {
        self.submit_setup(
            operation_id,
            request::SetupInput {
                relay_url,
                relay_operation: Some(relay_operation),
                access,
                ..Default::default()
            },
        )
    }

    fn submit_setup(&self, operation_id: &str, input: request::SetupInput) -> String {
        let id = self.operation_id("setup");
        let mut queued = false;
        self.shared.update(|draft| {
            let next = match self.enqueue_command(Command::Configure {
                operation_id: operation_id.into(),
                setup: request::SetupInput {
                    id: id.clone(),
                    ..input
                },
            }) {
                Ok(()) => {
                    queued = true;
                    SetupRequest::Pending {
                        id: id.clone(),
                        operation_id: operation_id.into(),
                        kind: SetupRequestKind::Configure,
                    }
                }
                Err(error) => SetupRequest::Rejected {
                    id: id.clone(),
                    error: error.into_failure(),
                },
            };
            draft.write().setup_request = next;
        });
        if queued {
            let _ = self.shared.wake.notify();
        }
        id
    }

    pub fn confirm_console(&self, setup_id: &str) -> bool {
        self.command(Command::ConfirmConsole {
            setup_id: setup_id.into(),
        })
    }

    pub fn guest_setup(&self, setup_id: &str) -> bool {
        let id = setup_id.to_owned();
        let mut accepted = false;
        let mut queued = false;
        self.shared.update(|draft| {
            let model = draft.read();
            if !model.can_guest_setup(&id) {
                tracing::debug!(
                    event = "desktop.setup_guest_ignored",
                    session_id = ?model.session_id,
                    setup_id = %id,
                    setup_state = model.setup.state_name(),
                    current_setup_id = model.setup.context().map(|ctx| ctx.id.as_str()),
                );
                return;
            }
            accepted = true;
            let operation_id = model
                .setup
                .context()
                .filter(|ctx| ctx.id == id)
                .map_or_default(|ctx| ctx.operation_id.clone());
            let next = match self.enqueue_command(Command::GuestSetup {
                setup_id: id.clone(),
            }) {
                Ok(()) => {
                    queued = true;
                    SetupRequest::Pending {
                        id,
                        operation_id,
                        kind: SetupRequestKind::Guest,
                    }
                }
                Err(error) => SetupRequest::Rejected {
                    id,
                    error: error.into_failure(),
                },
            };
            draft.write().setup_request = next;
        });
        if queued {
            let _ = self.shared.wake.notify();
        }
        accepted
    }

    pub fn cancel_setup(&self, setup_id: &str) -> bool {
        let id = setup_id.to_owned();
        let mut accepted = false;
        let mut queued = false;
        self.shared.update(|draft| {
            let model = draft.read();
            if !model.can_cancel_setup(&id) {
                tracing::debug!(
                    event = "desktop.setup_cancel_ignored",
                    session_id = ?model.session_id,
                    setup_id = %id,
                    setup_state = model.setup.state_name(),
                    current_setup_id = model.setup.context().map(|ctx| ctx.id.as_str()),
                );
                return;
            }
            accepted = true;
            let operation_id = model
                .setup
                .context()
                .filter(|ctx| ctx.id == id)
                .map(|ctx| ctx.operation_id.clone())
                .or_else(|| match &model.setup_request {
                    SetupRequest::Pending {
                        id: pending_id,
                        operation_id,
                        ..
                    } if pending_id == &id => Some(operation_id.clone()),
                    _ => None,
                })
                .unwrap_or_default();
            let next = match self.enqueue_command(Command::CancelSetup {
                setup_id: id.clone(),
            }) {
                Ok(()) => {
                    queued = true;
                    SetupRequest::Pending {
                        id,
                        operation_id,
                        kind: SetupRequestKind::Cancel {
                            acknowledged: false,
                        },
                    }
                }
                Err(error) => SetupRequest::Rejected {
                    id,
                    error: error.into_failure(),
                },
            };
            draft.write().setup_request = next;
        });
        if queued {
            let _ = self.shared.wake.notify();
        }
        accepted
    }

    pub fn resume(&self, operation_id: &str) {
        self.command(Command::Resume {
            operation_id: operation_id.into(),
        });
    }

    pub fn use_saved_settings(&self, operation_id: &str) {
        self.command(Command::UseSavedSettings {
            operation_id: operation_id.into(),
        });
    }

    pub fn switch_relay(&self, operation_id: &str, relay_url: &str) -> bool {
        self.command(Command::SwitchRelay {
            operation_id: operation_id.into(),
            relay_url: relay_url.into(),
        })
    }

    /// # Panics
    /// Panics if the application model mutex is poisoned.
    pub fn begin_shutdown(&self) {
        let _admission = self.shared.model.lock().expect("model lock");
        self.shared.closing.store(true, Ordering::Release);
        let _ = self.shared.wake.notify();
    }

    /// Must be called off the GUI executor. On macOS the host must join before `AppKit` terminates.
    /// # Panics
    /// Panics if a worker or application model mutex is poisoned.
    /// # Errors
    /// Returns the retained startup, shutdown, or worker failure after joining.
    pub fn join(&self) -> Result<(), HostFailure> {
        self.begin_shutdown();
        let mut guard = self.worker.lock().expect("worker lock");
        let failed = guard.take().is_some_and(|worker| worker.join().is_err());
        drop(guard);
        if failed {
            self.shared.update(|draft| {
                draft.set_connection(Connection::Closed(Err(HostFailure::ReleaseUnconfirmed(
                    "host worker panicked".into(),
                ))));
            });
        }
        match &self.model().connection {
            Connection::Closed(result) => result.clone(),
            _ => Err(HostFailure::ReleaseUnconfirmed(
                "host worker ended without a shutdown result".into(),
            )),
        }
    }
}
