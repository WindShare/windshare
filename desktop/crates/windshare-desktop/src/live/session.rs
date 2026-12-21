use super::host_store::{HostChange, HostStore, host_share_state};
use crate::{
    desktop::Desktop,
    feedback::ToastAction,
    flow_state::ShareRun,
    localization::{Text, language},
    model::{Overlay, Page, SettingsSection, ShareSource},
};
use gpui::{App, AppContext, Context, Entity, Subscription, Window};
use std::{
    collections::HashMap,
    sync::Arc,
    time::{Duration, SystemTime},
};
use windshare_host::{
    AccountProfile, AccountState, AccountStatus, AccountView, Allowance, ApprovalSource,
    Connection, Controller, Model, Nickname, ReceiveTransitions, RelayMode, RelayPreferences,
    SavedRelay, SetupStep, ShareState as HostShareState, StopOutcome,
};
use windshare_ui::Icon;

pub const PREVIEW_DEFAULT_FRONTEND: &str = "https://windshare.top";
// Smallest byte count >= 1.8 * 1024^3 so compact floor formatting renders "1.8 GB".
const PREVIEW_REMAINING_BYTES: u64 = 1_932_735_284;
const PREVIEW_REMAINING_PRIORITY_SECONDS: u64 = 10 * 60;

pub struct PreviewRuntime {
    pub delay: Duration,
    pub preferences: RelayPreferences,
    pub account: AccountView,
}

pub(super) fn share_operation_id(shares: &[crate::model::Share], id: usize) -> Option<&str> {
    shares
        .iter()
        .find(|share| share.id == id)
        .and_then(|share| {
            if let ShareSource::Native { operation_id } = &share.source {
                Some(operation_id.as_str())
            } else {
                None
            }
        })
}

pub enum Runtime {
    Preview(Box<PreviewRuntime>),
    Native(Box<Session>),
}

pub struct Session {
    pub host: Entity<HostStore>,
    pub interaction_epoch: u64,
    pub application: super::application::Application,
    pub presentations: std::collections::HashMap<String, ShareRun>,
    pub(super) quit: std::rc::Rc<super::quit::QuitCoordinator>,
    retry_wakeup: Option<gpui::Task<()>>,
}

fn retained_destination_path(source: &'static str, cx: &App) -> Option<String> {
    match cx
        .global::<crate::preferences::DownloadDirectorySettings>()
        .destination_path()
    {
        Ok(destination) => Some(destination),
        Err(error) => {
            tracing::warn!(
                event = "desktop.receive_retained_refresh_skipped",
                session = std::process::id(),
                source,
                %error,
            );
            None
        }
    }
}

impl Session {
    pub fn model<'a>(&self, cx: &'a App) -> &'a Arc<Model> {
        self.host.read(cx).model()
    }

    pub fn controller<'a>(&self, cx: &'a App) -> &'a Controller {
        self.host.read(cx).controller()
    }

    pub(crate) fn refresh_initial_retained_receives(&self, cx: &App) {
        if self.model(cx).connection != Connection::Connected {
            return;
        }
        if let Some(destination) = retained_destination_path("startup", cx) {
            self.controller(cx).receive_refresh_retained(destination);
        }
    }
}

impl Runtime {
    pub fn preview(delay: Duration) -> Self {
        Self::Preview(Box::new(PreviewRuntime {
            delay,
            preferences: RelayPreferences {
                mode: RelayMode::Automatic,
                community_nodes: true,
                community_notice: 0,
                frontend: PREVIEW_DEFAULT_FRONTEND.into(),
                custom_frontend: false,
                relays: vec![
                    SavedRelay {
                        url: "https://relay-hk.example.com".into(),
                        enabled: true,
                        console_url: Some("https://console.relay-hk.example.com".into()),
                        offered_frontend: Some("https://share.relay-hk.example.com".into()),
                    },
                    SavedRelay {
                        url: "https://relay-tokyo.example.net".into(),
                        enabled: false,
                        console_url: Some("https://console.relay-tokyo.example.net".into()),
                        offered_frontend: None,
                    },
                ],
                at_capacity: false,
            },
            account: AccountView {
                has_usable_allowance: true,
                status: AccountStatus {
                    profile_review: windshare_host::PendingProfileReview::default(),
                    registration_code_revision: 0,
                    active: true,
                    state: AccountState::Ready,
                    recovery: None,
                    selection: windshare_host::AccountSelection::Selected(
                        windshare_host::SelectedDevice {
                            account: "k9M4pQ2xL7vN8rT3wY6zBa".into(),
                            credential: "dR5tY8uI2oP4aS7fG9hJkL".into(),
                        },
                    ),
                    username: "alex_dev".into(),
                    profile: AccountProfile {
                        nickname: Some(Nickname {
                            value: "Alex".into(),
                            next_change_at: 0,
                        }),
                        email: "alex@example.com".into(),
                    },
                    pending_email: None,
                    allowance: Allowance::Available,
                    remaining_bytes: PREVIEW_REMAINING_BYTES,
                    remaining_priority_seconds: PREVIEW_REMAINING_PRIORITY_SECONDS,
                    reset_at: String::new(),
                    failure: None,
                },
                storage_path: String::new(),
                reset_local: "2026-11-21 08:00 CST".into(),
                nickname_change_local: String::new(),
                retry_local: None,
                operation: None,
                config_failure: None,
            },
        }))
    }

    pub(super) fn native(
        controller: Controller,
        quit: std::rc::Rc<super::quit::QuitCoordinator>,
        application: super::application::Application,
        window: &Window,
        cx: &mut App,
    ) -> Self {
        let host = cx.new(|cx| HostStore::new(controller, window, cx));
        Self::Native(Box::new(Session {
            host,
            interaction_epoch: 0,
            application,
            presentations: std::collections::HashMap::new(),
            quit,
            retry_wakeup: None,
        }))
    }

    pub const fn is_preview(&self) -> bool {
        matches!(self, Self::Preview(_))
    }

    pub fn selection_disabled(&self, cx: &App) -> bool {
        match self {
            Self::Preview(_) => false,
            Self::Native(session) => session.host.read(cx).selection_disabled(),
        }
    }

    pub fn setup_cancellation_error(&self, cx: &App) -> Option<String> {
        if let Self::Native(session) = self
            && let windshare_host::Setup::CancelFailed { error, .. } = &session.model(cx).setup
        {
            Some(language(cx).failure_message(error))
        } else {
            None
        }
    }

    pub fn status(&self, cx: &App) -> Text {
        let Self::Native(session) = self else {
            return Text::PreviewStatus;
        };
        match session.model(cx).connection {
            Connection::Starting => Text::StartingHost,
            Connection::Connected => Text::ReadyToShare,
            Connection::Reconnecting(_) => Text::ControlsReconnecting,
            Connection::Closing => Text::ClosingHost,
            Connection::Closed(_) => Text::HostClosed,
        }
    }
}

impl Desktop {
    pub(crate) fn initial_community_notice(
        runtime: &Runtime,
        cx: &App,
    ) -> crate::network::CommunityNoticeState {
        let mut state = crate::network::CommunityNoticeState::default();
        if let Runtime::Native(session) = runtime {
            let notice = session.model(cx).preferences.community_notice;
            if state.observe(notice) {
                tracing::info!(
                    event = "desktop.community_notice_shown",
                    session = std::process::id(),
                    notice,
                    source = "initial_model",
                );
            }
        }
        state
    }

    pub(crate) const fn interaction_epoch(&self) -> u64 {
        match &self.runtime {
            Runtime::Native(session) => session.interaction_epoch,
            Runtime::Preview(_) => 0,
        }
    }

    pub const fn page_available(&self, page: Page) -> bool {
        self.runtime.is_preview()
            || matches!(
                page,
                Page::Share
                    | Page::Receive
                    | Page::Shares
                    | Page::Transfers
                    | Page::Settings
                    | Page::SuperShare
            )
    }

    pub fn observe_runtime(
        host: &Entity<HostStore>,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) -> Subscription {
        let weak = cx.entity().downgrade();
        window.on_window_should_close(cx, move |window, cx| {
            let _ = weak.update(cx, |this, cx| this.request_quit(window, cx));
            false
        });
        let mut transitions = ReceiveTransitions::default();
        HostStore::observe_in(host, window, cx, move |this, change, window, cx| {
            this.on_host_changed(change, &mut transitions, window, cx);
        })
    }

    fn open_requested_approval(
        &self,
        setup: &windshare_host::Setup,
        window: &Window,
        cx: &mut Context<Self>,
    ) {
        let (
            Runtime::Native(session),
            windshare_host::Setup::Running {
                context,
                step: SetupStep::AwaitingApproval { approval, .. },
            },
        ) = (&self.runtime, setup)
        else {
            return;
        };
        if approval.verification_url.is_empty()
            || !session
                .host
                .update(cx, |host, _| host.take_browser_request(&context.id))
        {
            return;
        }
        // Consume the gesture even if the user has since left the setup page.
        let visible = match self.overlays.last().map(|frame| &frame.content) {
            Some(Overlay::SharingSetup(_, dialog)) => dialog.read(cx).shows_active_setup(cx),
            None => {
                context.operation_id.is_empty()
                    && self.page == Page::Settings
                    && self.settings_section == SettingsSection::Network
            }
            _ => false,
        };
        if approval.source == ApprovalSource::New
            && approval.service_login.is_none()
            && visible
            && window.is_visible()
            && window.is_window_active()
        {
            cx.open_url(&approval.verification_url);
        }
    }

    fn on_host_changed(
        &mut self,
        change: &HostChange,
        transitions: &mut ReceiveTransitions,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        let HostChange::ModelChanged {
            previous: previous_model,
            current: model,
        } = change
        else {
            cx.notify();
            return;
        };
        if let Runtime::Native(session) = &mut self.runtime {
            session.retry_wakeup = Self::schedule_retry_wakeups(model, cx);
        }
        if previous_model.setup != model.setup {
            self.open_requested_approval(&model.setup, window, cx);
        }
        self.network_ui.prune_expanded(&model.preferences);
        self.project_native_shares(model);
        self.sync_native_receive_state(previous_model, model, window, cx);
        self.apply_command_feedback(previous_model, model, cx);
        if previous_model.connection != Connection::Connected
            && model.connection == Connection::Connected
        {
            self.refresh_retained_receives(cx);
        }
        self.notify_receive_transitions(transitions, previous_model, model, window, cx);
        if self
            .account_ui
            .background_login_changed(previous_model, model)
        {
            self.notify_with_action(
                Text::AccountLoginAttention,
                Some(ToastAction::Dispatch(
                    Text::ViewAccount,
                    Icon::User,
                    crate::model::Action::SettingsSection(crate::model::SettingsSection::Account),
                )),
                cx,
            );
        }
        let notice = model.preferences.community_notice;
        if self.community_notice.observe(notice) {
            tracing::info!(
                event = "desktop.community_notice_shown",
                session = std::process::id(),
                notice,
                source = "host_update",
            );
        }
        if let Some(toast) = crate::network::relay_removed_toast(previous_model, model) {
            self.notify(toast, cx);
        }
        if self.should_close_unblocked_account_overlay(previous_model, model, cx) {
            self.close_overlay(window, cx);
        }
        // Close an enlarged QR overlay if its share stopped or failed externally so
        // it never degrades into an "unavailable QR" placeholder.
        if let Some(Overlay::ShareQr(share_id)) = self.overlays.last().map(|frame| &frame.content)
            && !self
                .shares
                .iter()
                .any(|share| share.id == *share_id && share.live())
        {
            self.close_overlay(window, cx);
        }
        cx.notify();
    }

    pub fn refresh_retained_receives(&self, cx: &mut Context<Self>) -> bool {
        let Runtime::Native(session) = &self.runtime else {
            return false;
        };
        let Some(destination) = retained_destination_path("runtime", cx) else {
            return false;
        };
        session.host.update(cx, |store, cx| {
            store.receive_refresh_retained(destination, cx)
        })
    }

    fn should_close_unblocked_account_overlay(
        &self,
        previous_model: &Model,
        model: &Model,
        cx: &App,
    ) -> bool {
        let Some(Overlay::Account(dialog)) = self.overlays.last().map(|frame| &frame.content)
        else {
            return false;
        };
        let crate::flow_state::ShareFlow::Running(run) = self.share_flow else {
            return false;
        };
        let Some(op_id) = share_operation_id(&self.shares, run.share_id) else {
            return false;
        };
        let dialog = dialog.read(cx);
        if dialog.has_error_feedback()
            || dialog.will_complete_on(model)
            || matches!(
                model.account_request,
                windshare_host::AccountRequest::Failed { .. }
                    | windshare_host::AccountRequest::Rejected { .. }
            )
        {
            return false;
        }
        self.page == Page::Share
            && matches!(
                host_share_state(previous_model, op_id),
                Some(HostShareState::AwaitingAuthorization { .. })
            )
            && host_share_state(model, op_id).is_some_and(|state| {
                matches!(
                    state,
                    HostShareState::Admitting
                        | HostShareState::Preparing { .. }
                        | HostShareState::Sharing { .. }
                )
            })
    }

    fn project_native_shares(&mut self, model: &Model) {
        if self.shares.is_empty() || model.operations.is_empty() {
            return;
        }
        let operations: HashMap<&str, &windshare_host::Operation> = model
            .operations
            .iter()
            .map(|op| (op.id.as_str(), op))
            .collect();
        let has_account = super::projection::has_official_account(model);
        for share in &mut self.shares {
            let ShareSource::Native { operation_id } = &share.source else {
                continue;
            };
            if let Some(operation) = operations.get(operation_id.as_str()) {
                let was_ready = share.live_publication().is_some();
                let locally_stopping = model.is_operation_stopping(&operation.id);
                super::projection::update_share(share, operation, has_account, locally_stopping);
                if !was_ready && share.live_publication().is_some() {
                    tracing::info!(
                        event = "share.ready",
                        operation = %operation.id,
                        share_id = share.id,
                        preview = false
                    );
                }
            }
        }
    }

    fn schedule_retry_wakeups(model: &Model, cx: &Context<Self>) -> Option<gpui::Task<()>> {
        // This timer only re-enables presentation at the host's deadline.
        // It never refreshes the directory or retries an operation.
        let mut deadlines: Vec<_> = model
            .operations
            .iter()
            .filter_map(|op| op.share())
            .filter_map(|share| match share.state {
                windshare_host::ShareState::AwaitingNetwork { blocking, .. } => {
                    super::blocking::retry_deadline(blocking)
                }
                _ => None,
            })
            .chain(
                model
                    .account
                    .as_ref()
                    .and_then(windshare_host::AccountView::nickname_deadline),
            )
            .filter(|at| *at > SystemTime::now())
            .collect();
        deadlines.sort_unstable();
        deadlines.dedup();
        (!deadlines.is_empty()).then(|| {
            cx.spawn(async move |view, cx| {
                for at in deadlines {
                    let delay = at.duration_since(SystemTime::now()).unwrap_or_default();
                    cx.background_executor().timer(delay).await;
                    if view.update(cx, |_, cx| cx.notify()).is_err() {
                        break;
                    }
                }
            })
        })
    }

    pub fn stop_native_share(&self, id: usize, cx: &mut App) -> StopOutcome {
        let Runtime::Native(session) = &self.runtime else {
            return StopOutcome::AlreadyEnded;
        };
        if session.quit.exiting() {
            // Shutdown already closes all shares; skip enqueue so a late click
            // never flashes a closing error banner during window teardown.
            tracing::debug!(
                event = "desktop.share_stop_ignored_exiting",
                session = std::process::id(),
                share_id = id,
            );
            return StopOutcome::AlreadyEnded;
        }
        let Some(share) = self.shares.iter().find(|share| share.id == id) else {
            return StopOutcome::AlreadyEnded;
        };
        let ShareSource::Native { operation_id } = &share.source else {
            return StopOutcome::AlreadyEnded;
        };
        session
            .host
            .update(cx, |store, cx| store.stop_operation(operation_id, cx))
    }
}
