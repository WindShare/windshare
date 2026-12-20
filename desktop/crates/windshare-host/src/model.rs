mod receive;
mod share;
pub use receive::ReceiveWireInput;
pub use receive::{
    BrowseLoading, ConflictPages, DiscardIntent, DiscardPrompt, ReceiveBreadcrumb,
    ReceiveBrowseInput, ReceiveCheckpointProgress, ReceiveCleanupScope, ReceiveConnectivity,
    ReceiveContentPath, ReceiveContinuation, ReceiveDownloadInput, ReceiveEntry, ReceiveEntryKind,
    ReceiveItemFailure, ReceiveOpenInput, ReceivePageError, ReceiveRecoveryIntent,
    ReceiveReviewTarget, ReceiveSelection, ReceiveSession, ReceiveSessionState, ReceiveTransfer,
    ReceiveTransferKind, ReceiveTransferState,
};
pub use share::{
    BlockingReason, CollisionMembers, Completion, CreationBlock, Failure, Outcome, RecoveryAction,
    RelayAvailability, RelayStatus, SelectedRoot, Selection, SelectionCollision,
    SetupConnectionProblem, Share, ShareAuthorization, ShareState, SiblingConflictKind,
    SourceInvalidName, SourceOmission, SourceOmissionCause, SourceOmissionReason, SourceOmissions,
    StopReason,
};

use crate::Setup;
use serde::Deserialize;
use std::{
    collections::{HashMap, HashSet},
    path::PathBuf,
};

#[derive(Clone, Debug, Deserialize)]
pub struct Snapshot {
    pub session_id: String,
    pub revision: u64,
    pub supershare_redemption: Option<crate::SuperShareRedemption>,
    pub shares: Vec<Share>,
    #[serde(default)]
    pub setup: Setup,
    #[serde(default)]
    pub preferences: crate::RelayPreferences,
    pub account: Option<crate::AccountView>,
    #[serde(default)]
    pub sender_trace: SenderTrace,
    #[serde(default)]
    pub receive_session: Option<ReceiveSession>,
    #[serde(default)]
    pub receives: Vec<ReceiveTransfer>,
    pub retained_scan_error: Option<Failure>,
}

#[derive(Clone, Copy, Debug, Default, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum SenderTrace {
    #[default]
    Unavailable,
    Off,
    On,
}

#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub enum SenderTraceChange {
    #[default]
    Idle,
    Applying,
    Failed,
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub enum Connection {
    Starting,
    Connected,
    Reconnecting(String),
    Closing,
    Closed(Result<(), crate::HostFailure>),
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub enum OperationState {
    Submitting,
    Accepted(Box<Share>),
    Rejected(Failure),
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Operation {
    pub id: String,
    pub paths: Vec<std::path::PathBuf>,
    pub state: OperationState,
}

impl Operation {
    pub fn share(&self) -> Option<&Share> {
        match &self.state {
            OperationState::Accepted(share) => Some(share),
            _ => None,
        }
    }

    pub fn failure(&self) -> Option<&Failure> {
        match &self.state {
            OperationState::Rejected(error) => Some(error),
            OperationState::Accepted(share) => share.failure(),
            OperationState::Submitting => None,
        }
    }

    pub fn error(&self) -> Option<&str> {
        match &self.state {
            OperationState::Rejected(error) => Some(&error.message),
            OperationState::Accepted(share) => share.error(),
            OperationState::Submitting => None,
        }
    }

    /// True once the host has rejected the operation or a stop/cancel has taken
    /// effect on the accepted share (either tearing down or settled).
    pub const fn is_ended(&self) -> bool {
        match &self.state {
            OperationState::Submitting => false,
            OperationState::Accepted(share) => share.is_ended(),
            OperationState::Rejected(_) => true,
        }
    }

    /// True once the operation has either published a live share link or ended,
    /// after which it can never return to pre-link setup or recovery.
    pub const fn left_setup_stage(&self) -> bool {
        match &self.state {
            OperationState::Submitting => false,
            OperationState::Accepted(share) => share.left_setup_stage(),
            OperationState::Rejected(_) => true,
        }
    }
}

/// Logical entry target for an in-flight single-entry receive launch
/// awaiting its host reply (authoritative snapshot or rejection).
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct PendingReceiveTarget {
    pub share_instance: String,
    pub target_path: String,
}

/// Locally accepted receive launch (download, resume, or redownload) awaiting
/// its host reply.
///
/// Every entry counts toward `Model::has_active_receives` so quitting before
/// the first host snapshot prompts instead of dropping the queued command;
/// `Entry` additionally binds a single-path target for Explorer row badges.
#[derive(Clone, Debug, PartialEq, Eq)]
pub enum PendingReceiveStart {
    Entry(PendingReceiveTarget),
    Unscoped,
}

impl PendingReceiveStart {
    pub const fn entry(&self) -> Option<&PendingReceiveTarget> {
        match self {
            Self::Entry(target) => Some(target),
            Self::Unscoped => None,
        }
    }
}

/// Active host work that quitting would interrupt or pause.
///
/// Projected as one value so quit confirmation and trace logs share a single
/// source of truth instead of re-deriving partial predicates.
#[derive(Clone, Copy, Default, PartialEq, Eq)]
pub struct UnfinishedWork(u8);

impl UnfinishedWork {
    const SHARES: u8 = 1 << 0;
    const RECEIVES: u8 = 1 << 1;
    const SETUP: u8 = 1 << 2;
    const ACCOUNT: u8 = 1 << 3;

    pub const fn is_empty(self) -> bool {
        self.0 == 0
    }

    pub const fn has_shares(self) -> bool {
        self.0 & Self::SHARES != 0
    }

    pub const fn has_receives(self) -> bool {
        self.0 & Self::RECEIVES != 0
    }

    pub const fn has_setup(self) -> bool {
        self.0 & Self::SETUP != 0
    }

    pub const fn has_account(self) -> bool {
        self.0 & Self::ACCOUNT != 0
    }
}

impl std::fmt::Debug for UnfinishedWork {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("UnfinishedWork")
            .field("shares", &self.has_shares())
            .field("receives", &self.has_receives())
            .field("setup", &self.has_setup())
            .field("account", &self.has_account())
            .finish()
    }
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Model {
    pub connection: Connection,
    pub session_id: Option<String>,
    pub log_directory: Option<PathBuf>,
    pub revision: u64,
    pub operations: Vec<Operation>,
    /// Operation IDs with a queued stop/cancel not yet reflected by a host snapshot.
    pub stopping_operations: HashSet<String>,
    /// Locally accepted receive launches (download, resume, or redownload)
    /// queued for the host and awaiting their reply.
    pub pending_receive_starts: HashMap<u64, PendingReceiveStart>,
    pub action_events: crate::ActionEvents,
    pub refresh_failures: crate::RefreshFailures,
    pub account_request: crate::AccountRequest,
    pub supershare_request: crate::SuperShareRequest,
    pub setup_request: crate::SetupRequest,
    pub sender_trace: SenderTrace,
    pub sender_trace_change: SenderTraceChange,
    pub setup: Setup,
    pub preferences: crate::RelayPreferences,
    pub account: Option<crate::AccountView>,
    pub receive_session: Option<ReceiveSession>,
    pub receives: Vec<ReceiveTransfer>,
    pub receive_open_request: crate::ReceiveOpenRequest,
}

impl Default for Model {
    fn default() -> Self {
        Self {
            connection: Connection::Starting,
            session_id: None,
            log_directory: None,
            revision: 0,
            operations: Vec::new(),
            stopping_operations: HashSet::new(),
            pending_receive_starts: HashMap::new(),
            action_events: crate::ActionEvents::default(),
            refresh_failures: crate::RefreshFailures::default(),
            account_request: crate::AccountRequest::Idle,
            supershare_request: crate::SuperShareRequest::default(),
            setup_request: crate::SetupRequest::Idle,
            sender_trace: SenderTrace::Unavailable,
            sender_trace_change: SenderTraceChange::Idle,
            setup: Setup::Idle,
            preferences: crate::RelayPreferences::default(),
            account: None,
            receive_session: None,
            receives: Vec::new(),
            receive_open_request: crate::ReceiveOpenRequest::Idle,
        }
    }
}

impl Model {
    pub fn has_pending_receive_start(&self, share_instance: &str, target_path: &str) -> bool {
        !share_instance.is_empty()
            && !target_path.is_empty()
            && self
                .pending_receive_starts
                .values()
                .filter_map(PendingReceiveStart::entry)
                .any(|target| {
                    target.share_instance == share_instance && target.target_path == target_path
                })
    }
    pub fn account_busy(&self) -> bool {
        self.account_request.is_pending()
            || self.account.as_ref().is_some_and(crate::AccountView::busy)
    }

    /// A completed command can still be waiting for the account file. Check
    /// both receipts so a later unrelated read error cannot revive a seen result.
    pub fn unresolved_login_id(&self) -> Option<&str> {
        match &self.account_request {
            crate::AccountRequest::Pending {
                id,
                action: crate::AccountAction::Login,
            } => Some(id),
            crate::AccountRequest::Failed { id, error } if error.awaits_login_readback() => self
                .account
                .as_ref()?
                .command_feedback(id, error)?
                .awaits_login_readback()
                .then_some(id),
            _ => None,
        }
    }

    /// A request for another code can also recover an already issued registration.
    pub const fn in_flight_registration_id(&self) -> Option<&str> {
        match &self.account_request {
            crate::AccountRequest::Pending {
                id,
                action:
                    crate::AccountAction::Register
                    | crate::AccountAction::Email
                    | crate::AccountAction::Verify
                    | crate::AccountAction::Resume,
            } => Some(id.as_str()),
            _ => None,
        }
    }

    pub const fn setup_pending(&self) -> bool {
        self.setup_request.is_pending()
    }

    /// Returns the active setup ID only when it belongs to `operation_id`
    /// (or any setup when `operation_id` is empty for the global/fallback modal).
    pub fn in_flight_setup_id(&self, operation_id: &str) -> Option<&str> {
        let owns = |setup_operation_id: &str| {
            operation_id.is_empty() || setup_operation_id == operation_id
        };
        match &self.setup_request {
            crate::SetupRequest::Pending {
                id,
                operation_id: request_operation_id,
                ..
            } => owns(request_operation_id).then_some(id.as_str()),
            _ if self.setup.busy() => self
                .setup
                .context()
                .filter(|ctx| owns(&ctx.operation_id))
                .map(|ctx| ctx.id.as_str()),
            _ => None,
        }
    }

    /// Resolves the terminal settlement of `setup_id` from a single priority order:
    /// a local `Pending` command fences stale host snapshots until acknowledged,
    /// then the authoritative host `Setup` owns any accepted workflow, and a local
    /// `Rejected` command surfaces enqueue or host-rejection errors that never
    /// reached `Model::setup`.
    pub fn setup_settlement(&self, setup_id: &str) -> Option<crate::SetupSettlement<'_>> {
        if setup_id.is_empty() {
            return None;
        }
        if matches!(
            &self.setup_request,
            crate::SetupRequest::Pending { id, .. } if id == setup_id
        ) {
            return None;
        }
        if self.setup.context().is_some_and(|ctx| ctx.id == setup_id) {
            return match &self.setup {
                Setup::Finished { .. } => Some(crate::SetupSettlement::Finished),
                Setup::Cancelled { .. } => Some(crate::SetupSettlement::Cancelled),
                Setup::Failed { error, .. } if self.setup.is_settled() => {
                    Some(crate::SetupSettlement::Failed(error))
                }
                _ => None,
            };
        }
        match &self.setup_request {
            crate::SetupRequest::Rejected { id, error } if id == setup_id => {
                Some(crate::SetupSettlement::Failed(error))
            }
            _ => None,
        }
    }

    pub fn waits_for_official_authorization(&self, operation_id: &str) -> bool {
        self.operations
            .iter()
            .find(|operation| operation.id == operation_id)
            .and_then(Operation::share)
            .is_some_and(|share| {
                matches!(
                    share.state,
                    ShareState::AwaitingAuthorization {
                        authorization: ShareAuthorization::Official
                    }
                )
            })
    }

    pub fn is_operation_stopping(&self, operation_id: &str) -> bool {
        self.stopping_operations.contains(operation_id)
            || self
                .operations
                .iter()
                .find(|operation| operation.id == operation_id)
                .and_then(Operation::share)
                .is_some_and(Share::is_stopping)
    }

    fn operation_ended(&self, operation: &Operation) -> bool {
        operation.is_ended() || self.stopping_operations.contains(&operation.id)
    }

    /// True when `operation_id` names a known operation that is rejected,
    /// locally fenced as stopping, or already in `Stopping`/`Finished`.
    /// Empty or unknown IDs return `false` so unscoped callers stay active.
    pub fn is_operation_ended(&self, operation_id: &str) -> bool {
        !operation_id.is_empty()
            && self
                .operations
                .iter()
                .find(|operation| operation.id == operation_id)
                .is_some_and(|operation| self.operation_ended(operation))
    }

    pub(crate) fn mark_operation_stopping(&mut self, operation_id: &str) {
        if self
            .operations
            .iter()
            .find(|operation| operation.id == operation_id)
            .is_some_and(|operation| !operation.is_ended())
        {
            self.stopping_operations.insert(operation_id.to_owned());
        }
    }

    pub(crate) fn clear_operation_stopping(&mut self, operation_id: &str) {
        self.stopping_operations.remove(operation_id);
    }

    pub(crate) fn prune_stopping_operations(&mut self) {
        let operations = &self.operations;
        self.stopping_operations.retain(|operation_id| {
            operations
                .iter()
                .find(|operation| operation.id == *operation_id)
                .is_some_and(|operation| !operation.is_ended())
        });
    }

    pub fn has_active_shares(&self) -> bool {
        self.operations.iter().any(|operation| {
            // Shares the user has already stopped only finish background relay
            // deregistration, which host shutdown joins without confirmation.
            !self.operation_ended(operation)
        })
    }

    pub fn has_active_receives(&self) -> bool {
        !self.pending_receive_starts.is_empty()
            || self.receives.iter().any(ReceiveTransfer::is_active)
    }

    fn operation_left_setup_stage(&self, operation_id: &str) -> bool {
        !operation_id.is_empty()
            && self
                .operations
                .iter()
                .find(|operation| operation.id == operation_id)
                .is_some_and(|operation| {
                    operation.left_setup_stage() || self.stopping_operations.contains(&operation.id)
                })
    }

    /// Returns the setup context while it still warrants UI attention: active
    /// setup/cancellation work (even after its share ends), or a paused pairing
    /// whose owning share still awaits a live link (including global Settings setups).
    pub fn live_setup(&self) -> Option<&crate::SetupContext> {
        let context = self.setup.context()?;
        if self.setup.has_active_work() {
            return Some(context);
        }
        (self.setup.is_paused_pairing() && !self.operation_left_setup_stage(&context.operation_id))
            .then_some(context)
    }

    pub fn unfinished_work(&self) -> UnfinishedWork {
        let mut bits = 0;
        if self.has_active_shares() {
            bits |= UnfinishedWork::SHARES;
        }
        if self.has_active_receives() {
            bits |= UnfinishedWork::RECEIVES;
        }
        if self.setup_pending() || self.setup.has_active_work() {
            bits |= UnfinishedWork::SETUP;
        }
        if self.account_busy() {
            bits |= UnfinishedWork::ACCOUNT;
        }
        UnfinishedWork(bits)
    }

    pub fn has_unfinished_work(&self) -> bool {
        !self.unfinished_work().is_empty()
    }

    pub(crate) fn matches_session(&self, snapshot: &Snapshot) -> bool {
        self.session_id
            .as_ref()
            .is_none_or(|session| session == &snapshot.session_id)
    }

    pub(crate) fn accepts_snapshot(&self, snapshot: &Snapshot) -> bool {
        self.matches_session(snapshot) && snapshot.revision > self.revision
    }

    pub fn can_cancel_setup(&self, setup_id: &str) -> bool {
        if setup_id.is_empty() {
            return false;
        }
        if matches!(
            &self.setup,
            Setup::Finished { context, .. } | Setup::Cancelled { context } if context.id == setup_id
        ) {
            return false;
        }
        if let crate::SetupRequest::Pending { id, kind, .. } = &self.setup_request {
            if id != setup_id {
                return false;
            }
            // Explicit cancellation must remain available even while a guest opt-in
            // is in flight so users can abort immediately if they change their mind.
            return matches!(
                kind,
                crate::SetupRequestKind::Configure | crate::SetupRequestKind::Guest
            );
        }
        (self.setup.has_active_work()
            || self.setup.is_paused_pairing()
            || self.setup.can_retry_revocation())
            && !matches!(self.setup, Setup::Cancelling { .. })
            && self.setup.context().is_some_and(|ctx| ctx.id == setup_id)
    }

    pub fn can_cancel_current_setup(&self) -> bool {
        self.setup
            .context()
            .is_some_and(|ctx| self.can_cancel_setup(&ctx.id))
    }

    pub fn can_guest_setup(&self, setup_id: &str) -> bool {
        if setup_id.is_empty() || self.setup_pending() {
            return false;
        }
        self.setup.offers_guest() && self.setup.context().is_some_and(|ctx| ctx.id == setup_id)
    }

    pub fn can_guest_current_setup(&self) -> bool {
        self.setup
            .context()
            .is_some_and(|ctx| self.can_guest_setup(&ctx.id))
    }

    pub(crate) fn can_reject(&self, operation_id: &str, error: &Failure) -> bool {
        self.operations
            .iter()
            .find(|op| op.id == operation_id)
            .is_some_and(
                |op| !matches!(&op.state, OperationState::Rejected(existing) if existing == error),
            )
    }

    pub fn reconcile(&mut self, snapshot: Snapshot) {
        if !self.accepts_snapshot(&snapshot) {
            return;
        }
        self.session_id = Some(snapshot.session_id);
        self.revision = snapshot.revision;
        self.setup = snapshot.setup;
        self.preferences = snapshot.preferences;
        self.account = snapshot.account;
        self.sender_trace = snapshot.sender_trace;
        self.receive_session = snapshot.receive_session;
        self.receives = snapshot.receives;
        self.refresh_failures.update(
            crate::RefreshSource::RetainedScan,
            snapshot.retained_scan_error,
        );
        self.supershare_request
            .reconcile(snapshot.supershare_redemption);
        self.reconcile_account_request();
        self.reconcile_setup_request();
        // A full snapshot replaces accepted state, but cannot erase unsent local
        // intents whose commands have not yet reached the host.
        let present: HashSet<&str> = snapshot
            .shares
            .iter()
            .map(|share| share.operation_id.as_str())
            .collect();
        self.operations.retain(|operation| {
            !matches!(operation.state, OperationState::Accepted(_))
                || present.contains(operation.id.as_str())
        });
        drop(present);
        let mut index_by_id: HashMap<String, usize> = self
            .operations
            .iter()
            .enumerate()
            .map(|(index, op)| (op.id.clone(), index))
            .collect();
        for share in snapshot.shares {
            if let Some(&index) = index_by_id.get(&share.operation_id) {
                let operation = &mut self.operations[index];
                if let ShareState::Sharing { task_id, .. } = &share.state
                    && operation.share().is_none_or(|previous| {
                        !matches!(previous.state, ShareState::Sharing { .. })
                    })
                {
                    tracing::info!(event = "share.engine_ready", host_session = ?self.session_id,
                        intent = %share.operation_id, operation = %share.operation_id,
                        task = %task_id, "Host made the share link usable");
                }
                operation.state = OperationState::Accepted(Box::new(share));
            } else {
                index_by_id.insert(share.operation_id.clone(), self.operations.len());
                self.operations.push(Operation {
                    id: share.operation_id.clone(),
                    paths: Vec::new(),
                    state: OperationState::Accepted(Box::new(share)),
                });
            }
        }
        // A snapshot may predate admission of queued creates. Keep those local
        // selections registered until their own reply or a newer snapshot arrives.
        self.prune_stopping_operations();
    }

    pub fn reject(&mut self, operation_id: &str, error: Failure) {
        self.stopping_operations.remove(operation_id);
        if let Some(operation) = self.operations.iter_mut().find(|op| op.id == operation_id) {
            operation.state = OperationState::Rejected(error);
        }
    }

    fn reconcile_account_request(&mut self) {
        let crate::AccountRequest::Pending { id, .. } = &self.account_request else {
            return;
        };
        let Some(operation) = self
            .account
            .as_ref()
            .and_then(|view| view.operation.as_ref())
            .filter(|op| &op.id == id)
        else {
            return;
        };
        match &operation.outcome {
            crate::AccountOutcome::Running => {}
            crate::AccountOutcome::Succeeded { completed } => {
                self.account_request = crate::AccountRequest::Succeeded {
                    id: id.clone(),
                    completed: *completed,
                };
            }
            crate::AccountOutcome::Failed { error } => {
                self.account_request = crate::AccountRequest::Failed {
                    id: id.clone(),
                    error: error.clone(),
                };
            }
        }
    }

    pub(crate) fn reconcile_setup_request(&mut self) {
        match &mut self.setup_request {
            crate::SetupRequest::Idle => {}
            crate::SetupRequest::Rejected { id, .. } => {
                // Once the host reaches a terminal state for the same setup, an
                // earlier command rejection (such as a failed CancelSetup) is
                // superseded by the authoritative host state.
                if self.setup.context().is_some_and(|ctx| ctx.id == *id) && self.setup.is_settled()
                {
                    self.setup_request = crate::SetupRequest::Idle;
                }
            }
            crate::SetupRequest::Pending { id, kind, .. } => {
                if self.setup.context().is_none_or(|ctx| &ctx.id != id) {
                    if matches!(
                        *kind,
                        crate::SetupRequestKind::Guest
                            | crate::SetupRequestKind::Cancel { acknowledged: true }
                    ) {
                        self.setup_request = crate::SetupRequest::Idle;
                    }
                    return;
                }
                let clear = match (&self.setup, *kind) {
                    (
                        Setup::Cancelling { .. },
                        crate::SetupRequestKind::Cancel { acknowledged },
                    ) => {
                        if !acknowledged {
                            *kind = crate::SetupRequestKind::Cancel { acknowledged: true };
                        }
                        false
                    }
                    (Setup::Finished { .. } | Setup::Cancelled { .. }, _)
                    | (
                        Setup::Running { .. } | Setup::Failed { .. } | Setup::CancelFailed { .. },
                        crate::SetupRequestKind::Configure,
                    ) => true,
                    (setup, crate::SetupRequestKind::Cancel { acknowledged: true }) => {
                        // CancelFailed / RetryCancel must release the request so the user can retry cleanup.
                        matches!(
                            setup,
                            Setup::CancelFailed { .. }
                                | Setup::Failed {
                                    recovery: Some(crate::SetupRecovery::RetryCancel),
                                    ..
                                }
                        ) || setup.is_settled()
                    }
                    (setup, crate::SetupRequestKind::Guest) => !setup.offers_guest(),
                    _ => false,
                };
                if clear {
                    self.setup_request = crate::SetupRequest::Idle;
                }
            }
        }
    }
}

#[cfg(test)]
#[path = "model_tests.rs"]
mod tests;
