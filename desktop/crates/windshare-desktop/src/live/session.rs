use super::host_store::{HostChange, HostStore, host_share_state};
use crate::{
    desktop::Desktop,
    flow_state::ShareRun,
    localization::{Text, language},
    model::{Overlay, Page, ShareSource},
};
use gpui::{App, AppContext, Context, Entity, Subscription, Window};
use std::{
    collections::HashMap,
    sync::Arc,
    time::{Duration, SystemTime},
};
use windshare_host::{
    AccountProfile, AccountState, AccountStatus, AccountView, Allowance, Connection, Controller,
    Model, Nickname, RelayMode, RelayPreferences, SavedRelay, ShareState as HostShareState,
};

pub const PREVIEW_DEFAULT_FRONTEND: &str = "https://windshare.top";
const PREVIEW_REMAINING_BYTES: u64 = 1_932_735_283;
const PREVIEW_REMAINING_PRIORITY_SECONDS: u64 = 10 * 60;

pub struct PreviewRuntime {
    pub delay: Duration,
    pub preferences: RelayPreferences,
    pub account: AccountView,
}

fn share_operation_id(shares: &[crate::model::Share], id: usize) -> Option<&str> {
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

#[derive(Clone, Copy, PartialEq, Eq)]
pub enum QuitState {
    Running,
    Confirming,
    Exiting,
}

pub struct Session {
    pub host: Entity<HostStore>,
    pub picking: bool,
    #[cfg(windows)]
    pub picker: Option<windshare_activation::windows::picker::Picker>,
    pub interaction_epoch: u64,
    pub application: super::application::Application,
    pub presentations: std::collections::HashMap<String, ShareRun>,
    pub quit_state: QuitState,
    pub error: Option<String>,
    retry_wakeup: Option<gpui::Task<()>>,
}

impl Session {
    pub fn model<'a>(&self, cx: &'a App) -> &'a Arc<Model> {
        self.host.read(cx).model()
    }

    pub fn controller<'a>(&self, cx: &'a App) -> &'a Controller {
        self.host.read(cx).controller()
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
                status: AccountStatus {
                    active: true,
                    state: AccountState::Ready,
                    email_code_pending: false,
                    account: "k9M4pQ2xL7vN8rT3wY6zBa".into(),
                    credential: "dR5tY8uI2oP4aS7fG9hJkL".into(),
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
                    reason: String::new(),
                },
                reset_local: "2026-11-21 08:00 CST".into(),
                nickname_change_local: String::new(),
                operation: None,
                config_failure: None,
            },
        }))
    }

    pub fn native(
        controller: Controller,
        application: super::application::Application,
        window: &Window,
        cx: &mut App,
    ) -> Self {
        let host = cx.new(|cx| HostStore::new(controller, window, cx));
        Self::Native(Box::new(Session {
            host,
            picking: false,
            #[cfg(windows)]
            picker: None,
            interaction_epoch: 0,
            application,
            presentations: std::collections::HashMap::new(),
            quit_state: QuitState::Running,
            error: None,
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

    pub fn notice(
        &self,
        rendered_config: Option<&windshare_host::ConfigFailure>,
        cx: &App,
    ) -> Option<String> {
        let Self::Native(session) = self else {
            return None;
        };
        let model = session.model(cx);
        select_runtime_notice(
            session.error.as_deref(),
            model.command_error.as_ref(),
            &model.connection,
            rendered_config,
            language(cx),
        )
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
            Connection::Closing => Text::ClosingShares,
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
                Page::Share | Page::Shares | Page::Settings | Page::SuperShare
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
        HostStore::observe_in(host, window, cx, |this, change, window, cx| {
            this.on_host_changed(change, window, cx);
        })
    }

    fn on_host_changed(
        &mut self,
        change: &HostChange,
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
        if let windshare_host::Setup::Running {
            verification_url,
            service_login: None,
            ..
        } = &model.setup
            && !verification_url.is_empty()
            && !matches!(
                &previous_model.setup,
                windshare_host::Setup::Running { verification_url: previous, .. } if previous == verification_url
            )
        {
            cx.open_url(verification_url);
        }
        self.network_ui.prune_expanded(&model.preferences);
        self.project_native_shares(model);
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

    pub fn stop_native_share(&self, id: usize, cx: &mut App) {
        let Runtime::Native(session) = &self.runtime else {
            return;
        };
        if matches!(session.quit_state, QuitState::Exiting) {
            return;
        }
        let Some(share) = self.shares.iter().find(|share| share.id == id) else {
            return;
        };
        let ShareSource::Native { operation_id } = &share.source else {
            return;
        };
        let operation_id = operation_id.clone();
        let host = session.host.clone();
        let task_to_stop = {
            let store = host.read(cx);
            let accepted = store
                .model()
                .operations
                .iter()
                .find(|op| op.id == operation_id)
                .and_then(windshare_host::Operation::share);
            match accepted.map(|task| &task.state) {
                Some(windshare_host::ShareState::Sharing { task_id, .. }) => {
                    Some(Some(task_id.clone()))
                }
                Some(
                    windshare_host::ShareState::Stopping { .. }
                    | windshare_host::ShareState::Finished { .. },
                ) => None,
                _ => Some(None),
            }
        };
        if let Some(task_id) = task_to_stop {
            host.update(cx, |store, cx| {
                if let Some(task_id) = task_id {
                    store.stop_share(&task_id, cx);
                } else {
                    store.cancel_share(&operation_id, cx);
                }
            });
        }
    }
}

fn select_runtime_notice(
    session_error: Option<&str>,
    command_error: Option<&windshare_host::Failure>,
    connection: &Connection,
    rendered_config: Option<&windshare_host::ConfigFailure>,
    locale: crate::localization::Language,
) -> Option<String> {
    if let Some(error) = session_error {
        return Some(error.to_owned());
    }
    if let Some(error) = command_error {
        // Suppress the global command banner when the active page card already
        // renders the exact same ConfigFailure (for example, EmptyEnvPath on
        // Official Account settings or a blocked share card).
        let duplicated =
            rendered_config.is_some() && error.config_failure.as_deref() == rendered_config;
        if !duplicated {
            return Some(locale.failure_message(error));
        }
    }
    if let Connection::Closed(Err(error)) = connection {
        Some(error.clone())
    } else {
        None
    }
}

#[cfg(test)]
#[path = "session_tests.rs"]
mod tests;
