use super::{
    SetupDialog, SetupDialogEvent, SetupPage, SetupSource,
    relay_preferences::{prompt_reauthorize_relay, prompt_remove_relay},
    setup_finished_feedback,
};
use crate::{
    live::{HostChange, host_share_running, host_share_state},
    localization::Text,
    model::SharingSetupTarget,
};
use gpui::{App, Context, Window};
use windshare_host::{
    Failure, Model, Operation, PreferenceEdit, RelayAccess, RelayOperation, SelectedRoot, Setup,
    SetupSettlement, ShareState as HostShareState,
};
use windshare_ui::Icon;

#[cfg(test)]
#[path = "dialog_host_tests.rs"]
mod tests;

pub(super) struct RelayTarget {
    pub operation: RelayOperation,
    pub url: String,
}

pub(super) struct TrackedSetup {
    id: String,
    relay: Option<RelayTarget>,
}

impl TrackedSetup {
    pub(super) const fn by_id(id: String) -> Self {
        Self { id, relay: None }
    }

    pub(super) const fn relay(id: String, operation: RelayOperation, url: String) -> Self {
        Self {
            id,
            relay: Some(RelayTarget { operation, url }),
        }
    }

    fn failure_target(self, setup: &Setup, error: &Failure) -> Option<RelayTarget> {
        // Saved configuration errors affect every relay, even after editing the address.
        if error.config_failure.is_some() {
            return None;
        }
        // A reopened dialog may only have the request ID until the host accepts it.
        self.relay.or_else(|| {
            let ctx = setup
                .context()
                .filter(|ctx| ctx.id == self.id && !ctx.relay_url.is_empty())?;
            Some(RelayTarget {
                operation: ctx.relay_operation?,
                url: ctx.relay_url.clone(),
            })
        })
    }
}

pub(super) enum DialogFeedback {
    Notice(Text),
    Failure {
        error: Box<Failure>,
        relay: Option<RelayTarget>,
    },
    RevocationPending {
        setup_id: String,
    },
}

impl DialogFeedback {
    pub(super) fn from_failure(setup: &Setup, request: TrackedSetup, error: &Failure) -> Self {
        // A rejected command leaves the previous setup intact. Its recovery
        // actions apply only to the request that owns that setup.
        if revocation_pending_for(setup, &request.id) {
            return Self::RevocationPending {
                setup_id: request.id,
            };
        }
        Self::Failure {
            error: Box::new(error.clone()),
            relay: request.failure_target(setup, error),
        }
    }
}

pub(super) fn revocation_pending_for(setup: &Setup, setup_id: &str) -> bool {
    setup.can_retry_revocation() && setup.context().is_some_and(|ctx| ctx.id == setup_id)
}

pub struct ShareDisplay {
    pub name: String,
    pub symbol: Icon,
    pub ended: bool,
    pub live: bool,
}

pub struct OtherRunningSetup {
    pub share_name: Option<String>,
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub(super) enum RelayAction {
    Connect,
    ReplacePairing(String),
    CancelFirst,
}

fn relay_action_for(
    setup: &Setup,
    operation_id: &str,
    page: SetupPage,
    relay_url: &str,
    access_key: &str,
) -> RelayAction {
    let matches = |ctx: &windshare_host::SetupContext| {
        ctx.operation_id == operation_id
            && ctx.relay_operation.is_some_and(|operation| {
                page == SetupPage::Relay(operation) && relay_url == ctx.relay_url
            })
    };
    // Submitting the same relay while it requires cancellation would overwrite
    // RecoveryCancel with RecoveryBlocked and hide the Cancel setup action.
    if setup.requires_cancellation() && setup.context().is_some_and(matches) {
        return RelayAction::CancelFirst;
    }
    let Some(pairing) = setup.replaceable_pairing() else {
        return RelayAction::Connect;
    };
    if !matches(pairing) || access_key.is_empty() {
        return RelayAction::Connect;
    }
    RelayAction::ReplacePairing(pairing.id.clone())
}

fn keeps_in_flight(model: &Model, setup_id: &str) -> bool {
    if matches!(
        &model.setup_request,
        windshare_host::SetupRequest::Pending { id, .. } if id == setup_id
    ) {
        return true;
    }
    model.setup.has_active_work() && model.setup.context().is_some_and(|ctx| ctx.id == setup_id)
}

impl SetupDialog {
    pub(super) fn relay_action(&self, cx: &App) -> RelayAction {
        relay_action_for(
            self.setup(cx),
            self.operation_id(),
            self.page,
            self.relay.read(cx).value().trim(),
            self.access_key.read(cx).value().trim(),
        )
    }

    pub fn submit(&mut self, cx: &mut Context<Self>) {
        if !self.is_preview()
            && (self.selection_disabled(cx)
                || self.pending(cx)
                || self.share_ended(cx)
                || !self.setup(cx).can_configure())
        {
            return;
        }
        match self.page {
            SetupPage::Selection => {}
            SetupPage::Relay(relay_operation) => {
                let relay_url = self.relay.read(cx).value().trim().to_owned();
                if relay_url.is_empty() {
                    return;
                }
                if self.is_preview() {
                    cx.emit(SetupDialogEvent::PreviewRelay(relay_url));
                    return;
                }
                let access_key = self.access_key.read(cx).value().trim().to_owned();
                let access = match self.relay_action(cx) {
                    RelayAction::CancelFirst => return,
                    RelayAction::ReplacePairing(replace_setup_id) => RelayAccess::ReplacePairing {
                        replace_setup_id,
                        access_key,
                    },
                    RelayAction::Connect if access_key.is_empty() => RelayAccess::Pair,
                    RelayAction::Connect => RelayAccess::Key { access_key },
                };
                if let SetupSource::Native { host, operation_id } = &self.source {
                    let host = host.clone();
                    let operation_id = operation_id.clone();
                    self.feedback = None;
                    // A rejection may leave the previous relay in the host snapshot.
                    let id = host.update(cx, |host, cx| {
                        host.submit_relay_setup(
                            &operation_id,
                            relay_operation,
                            relay_url.clone(),
                            access,
                            cx,
                        )
                    });
                    self.in_flight = Some(TrackedSetup::relay(id, relay_operation, relay_url));
                }
            }
            SetupPage::ReceiverSite => {
                let url = self.frontend.read(cx).value().trim().to_owned();
                if url.is_empty() || url == self.prefs(cx).frontend {
                    return;
                }
                if self.is_preview() {
                    cx.emit(SetupDialogEvent::PreviewFrontend(url));
                    return;
                }
                self.apply_preference(PreferenceEdit::Frontend(url), cx);
            }
        }
        cx.notify();
    }

    pub(super) fn apply_preference(&mut self, edit: PreferenceEdit, cx: &mut Context<Self>) {
        if self.is_preview() {
            cx.emit(SetupDialogEvent::PreviewPreference(edit));
            return;
        }
        if self.pending(cx)
            || !self.setup(cx).can_configure()
            || self.selection_disabled(cx)
            || self.share_ended(cx)
        {
            return;
        }
        let SetupSource::Native { host, operation_id } = &self.source else {
            return;
        };
        let host = host.clone();
        let operation_id = operation_id.clone();
        self.feedback = None;
        let id = host.update(cx, |host, cx| {
            host.submit_preference(&operation_id, edit, cx)
        });
        self.in_flight = Some(TrackedSetup::by_id(id));
        cx.notify();
    }

    pub(super) fn switch_share_relay(&self, relay_url: &str, cx: &mut Context<Self>) {
        if self.share_ended(cx) {
            return;
        }
        if let SetupSource::Native { host, operation_id } = &self.source
            && !operation_id.is_empty()
            && host
                .read(cx)
                .controller()
                .switch_relay(operation_id, relay_url)
        {
            cx.emit(SetupDialogEvent::Close);
        }
    }

    pub(super) fn use_saved_settings(&self, cx: &App) {
        if self.share_ended(cx) {
            return;
        }
        if let SetupSource::Native { host, operation_id } = &self.source
            && !operation_id.is_empty()
        {
            host.read(cx).controller().use_saved_settings(operation_id);
        }
    }

    pub(super) fn cancel_setup(&mut self, setup_id: &str, cx: &mut Context<Self>) {
        let SetupSource::Native { host, .. } = &self.source else {
            return;
        };
        if host.read(cx).selection_disabled() {
            return;
        }
        if host.update(cx, |host, cx| host.cancel_setup(setup_id, cx)) {
            self.in_flight = Some(TrackedSetup::by_id(setup_id.to_owned()));
        }
        cx.notify();
    }

    pub(super) fn guest_setup(&mut self, cx: &mut Context<Self>) {
        let SetupSource::Native { host, .. } = &self.source else {
            return;
        };
        let store = host.read(cx);
        if store.selection_disabled() {
            return;
        }
        let Some(setup_id) = store.model().setup.context().map(|ctx| ctx.id.clone()) else {
            return;
        };
        let host = host.clone();
        if host.update(cx, |host, cx| host.guest_setup(&setup_id, cx)) {
            self.in_flight = Some(TrackedSetup::by_id(setup_id));
        }
        cx.notify();
    }

    pub(super) fn confirm_reauthorize_relay(
        &self,
        relay_url: String,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        if self.busy(cx) || self.is_preview() {
            return;
        }
        let confirmed = prompt_reauthorize_relay(&relay_url, window, cx);
        cx.spawn_in(window, async move |view, cx| {
            if !confirmed.await {
                return;
            }
            let _ = view.update_in(cx, |this, _, cx| {
                if this.busy(cx)
                    || !this
                        .prefs(cx)
                        .relays
                        .iter()
                        .any(|relay| relay.url == relay_url)
                {
                    return;
                }
                this.expanded_relay = None;
                tracing::info!(
                    event = "desktop.relay_reauthorize_confirmed",
                    session = std::process::id()
                );
                this.prepare_relay_authorization(relay_url, cx);
            });
        })
        .detach();
    }

    pub(super) fn confirm_remove_relay(
        &self,
        relay_url: String,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        if self.busy(cx) {
            return;
        }
        let confirmed = prompt_remove_relay(&relay_url, window, cx);
        cx.spawn_in(window, async move |view, cx| {
            if !confirmed.await {
                return;
            }
            let _ = view.update_in(cx, |this, _, cx| {
                if this.busy(cx)
                    || !this
                        .prefs(cx)
                        .relays
                        .iter()
                        .any(|relay| relay.url == relay_url)
                {
                    return;
                }
                this.expanded_relay = None;
                tracing::info!(
                    event = "desktop.relay_remove_confirmed",
                    session = std::process::id()
                );
                this.apply_preference(PreferenceEdit::Remove(relay_url), cx);
            });
        })
        .detach();
    }

    pub(super) fn on_host_updated(&mut self, change: &HostChange, cx: &mut Context<Self>) {
        let HostChange::ModelChanged {
            previous: previous_model,
            current: model,
        } = change
        else {
            cx.notify();
            return;
        };
        if let Some(url) = &self.expanded_relay
            && !model
                .preferences
                .relays
                .iter()
                .any(|relay| &relay.url == url)
        {
            self.expanded_relay = None;
        }
        let op_id = self.operation_id().to_owned();
        let previous_page = self.page;
        let previous_form_visible = form_visible_for(previous_model, &op_id);
        let finished = self.settle_in_flight(model, cx);
        match dialog_close_action(self.target, previous_model, model, &op_id, finished) {
            DialogCloseAction::CompleteWithToast => {
                let toast = match self.feedback.take() {
                    Some(DialogFeedback::Notice(label)) => Some(label),
                    _ => None,
                };
                cx.emit(SetupDialogEvent::Completed(toast));
                return;
            }
            DialogCloseAction::CloseWithoutToast => {
                tracing::info!(
                    event = "desktop.setup_dialog_closed_for_ended_share",
                    session = std::process::id(),
                    operation_id = %op_id,
                    stopping = model.is_operation_stopping(&op_id),
                );
                cx.emit(SetupDialogEvent::Close);
                return;
            }
            DialogCloseAction::StayOpen => {}
        }
        if self.page != previous_page {
            cx.emit(SetupDialogEvent::PageChanged);
        } else if form_visible_for(model, &op_id) != previous_form_visible {
            cx.emit(SetupDialogEvent::FocusChanged);
        }
        cx.notify();
    }

    fn settle_in_flight(&mut self, model: &Model, cx: &mut Context<Self>) -> bool {
        let Some(tracked) = self.in_flight.take() else {
            return false;
        };
        match model.setup_settlement(&tracked.id) {
            Some(SetupSettlement::Finished) => {
                self.clear_access_key(cx);
                self.page = SetupPage::Selection;
                self.feedback = setup_finished_feedback(model).map(DialogFeedback::Notice);
                true
            }
            Some(SetupSettlement::Cancelled) => {
                self.clear_access_key(cx);
                self.feedback = Some(DialogFeedback::Notice(Text::SetupCancelled));
                false
            }
            Some(SetupSettlement::Failed(error)) => {
                tracing::debug!(
                    event = "desktop.setup_dialog_failed",
                    session_id = ?model.session_id,
                    setup_id = %tracked.id,
                    host_setup_id = model.setup.context().map(|ctx| ctx.id.as_str()),
                    error_code = %error.code,
                    retry_revocation = revocation_pending_for(&model.setup, &tracked.id),
                );
                self.feedback = Some(DialogFeedback::from_failure(&model.setup, tracked, error));
                false
            }
            None => {
                if keeps_in_flight(model, &tracked.id) {
                    self.in_flight = Some(tracked);
                } else {
                    tracing::debug!(
                        event = "desktop.setup_dialog_tracking_released",
                        session_id = ?model.session_id,
                        setup_id = %tracked.id,
                        host_setup_id = model.setup.context().map(|ctx| ctx.id.as_str()),
                        paused = model.setup.is_paused_pairing(),
                    );
                }
                false
            }
        }
    }
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(super) enum DialogCloseAction {
    StayOpen,
    CompleteWithToast,
    CloseWithoutToast,
}

pub(super) fn dialog_close_action(
    target: SharingSetupTarget,
    previous: &Model,
    current: &Model,
    operation_id: &str,
    setup_finished: bool,
) -> DialogCloseAction {
    match target {
        SharingSetupTarget::Defaults => {
            if setup_finished {
                DialogCloseAction::CompleteWithToast
            } else {
                DialogCloseAction::StayOpen
            }
        }
        SharingSetupTarget::RecoverShare(_) | SharingSetupTarget::SwitchRelay(_) => {
            if current.is_operation_ended(operation_id) {
                // A share-scoped modal cannot configure an ended operation; close
                // without a setup toast so the underlying share outcome is visible.
                return DialogCloseAction::CloseWithoutToast;
            }
            let prev = host_share_state(previous, operation_id);
            let next = host_share_state(current, operation_id);
            let auth_completed = matches!(target, SharingSetupTarget::RecoverShare(_))
                && matches!(prev, Some(HostShareState::AwaitingAuthorization { .. }))
                && setup_finished
                && matches!(
                    &current.setup,
                    Setup::Finished { context, .. }
                        if context.operation_id == operation_id
                            && context.relay_operation == Some(RelayOperation::AuthorizeDevice)
                            && context.relay_saved
                );
            let share_unblocked = prev.is_some_and(|s| !host_share_running(s))
                && next.is_some_and(host_share_running);
            if auth_completed || share_unblocked {
                DialogCloseAction::CompleteWithToast
            } else {
                DialogCloseAction::StayOpen
            }
        }
    }
}

pub(super) fn setup_shows_progress(setup: &Setup) -> bool {
    let connecting = setup.context().is_some_and(|ctx| !ctx.relay_url.is_empty());
    setup.busy() && connecting || (setup.has_active_work() && setup.requires_cancellation())
}

pub(super) fn other_running_for_model(
    model: &Model,
    operation_id: &str,
) -> Option<OtherRunningSetup> {
    model
        .setup
        .configuration_blocker_for(operation_id)
        .map(|ctx| OtherRunningSetup {
            share_name: model
                .operations
                .iter()
                .find(|op| op.id == ctx.operation_id)
                .map(operation_name),
        })
}

fn form_visible_for(model: &Model, operation_id: &str) -> bool {
    other_running_for_model(model, operation_id).is_none() && !setup_shows_progress(&model.setup)
}

fn operation_name(operation: &Operation) -> String {
    if let Some(root) = operation
        .share()
        .and_then(|share| share.selection.as_ref())
        .and_then(|selection| selection.root.as_ref())
    {
        return match root {
            SelectedRoot::File { name, .. } | SelectedRoot::Directory { name } => name.clone(),
        };
    }
    let name = operation.paths.first().map_or_else(String::new, |path| {
        path.file_name()
            .unwrap_or(path.as_os_str())
            .to_string_lossy()
            .into_owned()
    });
    let count = operation.paths.len();
    if count > 1 {
        format!("{name} + {}", count - 1)
    } else {
        name
    }
}

pub(super) fn operation_display(model: &Model, operation_id: &str) -> Option<ShareDisplay> {
    if operation_id.is_empty() {
        return None;
    }
    let operation = model.operations.iter().find(|op| op.id == operation_id)?;
    let symbol = match operation
        .share()
        .and_then(|share| share.selection.as_ref())
        .and_then(|selection| selection.root.as_ref())
    {
        Some(SelectedRoot::File { .. }) => Icon::File,
        _ => Icon::Folder,
    };
    let ended = model.is_operation_ended(operation_id);
    let live = !ended
        && operation
            .share()
            .is_some_and(|share| matches!(share.state, HostShareState::Sharing { .. }));
    Some(ShareDisplay {
        name: operation_name(operation),
        symbol,
        ended,
        live,
    })
}
