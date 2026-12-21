use super::{MAX_ACTIVE_RELAYS, SetupDialog, SetupDialogEvent, SetupPage, SetupSource};
use crate::{
    desktop::Desktop,
    live::Runtime,
    localization::Text,
    model::{Overlay, Page, SettingsSection, ShareError, ShareSource, SharingSetupTarget},
};
use gpui::{App, Context, Window, prelude::*};
use windshare_host::{AccountState, RelayOperation, SavedRelay, ShareAuthorization};

impl Desktop {
    pub(crate) fn native_operation(&self, id: usize) -> Option<&str> {
        self.shares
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

    fn open_setup_dialog(
        &mut self,
        target: SharingSetupTarget,
        page: SetupPage,
        initial_relay_url: Option<String>,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) -> gpui::Entity<SetupDialog> {
        let operation_id = target
            .share_id()
            .and_then(|id| self.native_operation(id))
            .unwrap_or("")
            .to_owned();
        let source = match &self.runtime {
            Runtime::Native(session) => SetupSource::Native {
                host: session.host.clone(),
                operation_id,
            },
            Runtime::Preview(preview) => SetupSource::Preview {
                prefs: preview.preferences.clone(),
            },
        };
        let scope = cx.focus_handle();
        let dialog = cx.new(|cx| {
            SetupDialog::new(
                target,
                source,
                page,
                initial_relay_url,
                scope.clone(),
                window,
                cx,
            )
        });
        let initial_focus = dialog.read(cx).focus_target(cx);
        let subscription = cx.subscribe_in(&dialog, window, |this, dialog, event, window, cx| {
            this.handle_setup_dialog_event(dialog, event.clone(), window, cx);
        });
        let overlay = Overlay::SharingSetup(target, dialog.clone());
        // The host owns a single global setup workflow; navigating to the active
        // setup replaces the current setup modal rather than stacking duplicates.
        if self
            .overlays
            .last()
            .is_some_and(|frame| matches!(frame.content, Overlay::SharingSetup(..)))
        {
            self.replace_top_overlay(
                overlay,
                scope,
                &initial_focus,
                Some(subscription),
                window,
                cx,
            );
        } else {
            self.open_scoped_overlay(
                overlay,
                scope,
                &initial_focus,
                Some(subscription),
                window,
                cx,
            );
        }
        dialog
    }

    fn is_top_setup_dialog(&self, dialog: &gpui::Entity<SetupDialog>) -> bool {
        matches!(
            self.overlays.last().map(|frame| &frame.content),
            Some(Overlay::SharingSetup(_, top)) if top == dialog
        )
    }

    fn handle_setup_dialog_event(
        &mut self,
        dialog: &gpui::Entity<SetupDialog>,
        event: SetupDialogEvent,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        if !self.is_top_setup_dialog(dialog) {
            tracing::debug!(
                event = "desktop.setup_dialog_event_ignored",
                session = std::process::id(),
                overlay_depth = self.overlays.len(),
            );
            return;
        }
        match event {
            SetupDialogEvent::PageChanged | SetupDialogEvent::FocusChanged => {
                let focus = dialog.read(cx).focus_target(cx);
                window.focus(&focus, cx);
            }
            SetupDialogEvent::ReturnToRunningSetup => self.return_to_sharing_setup(window, cx),
            SetupDialogEvent::Completed(toast) => {
                self.close_overlay(window, cx);
                if let Some(message) = toast {
                    self.notify(message, cx);
                }
            }
            SetupDialogEvent::Close => self.close_overlay(window, cx),
            SetupDialogEvent::PreviewRelay(url) => self.save_preview_relay(url, window, cx),
            SetupDialogEvent::PreviewFrontend(url) => self.save_preview_frontend(url, window, cx),
            SetupDialogEvent::PreviewPreference(edit) => {
                self.apply_preview_preference(edit, cx);
            }
        }
        cx.notify();
    }

    pub fn configure_share(&mut self, id: usize, window: &mut Window, cx: &mut Context<Self>) {
        let Some(share) = self.shares.iter().find(|share| share.id == id) else {
            return;
        };
        let authorization = share.authorization().cloned();
        let finished = share.finished();
        let anonymous_disallowed = matches!(
            share.error(),
            Some(ShareError::RelayAnonymousDisallowed { .. })
        );
        let id = if finished {
            let Some(repeated) = self.repeat_native_share(id, window, cx) else {
                return;
            };
            repeated
        } else {
            id
        };
        if matches!(authorization, Some(ShareAuthorization::Official))
            && let Some(account) = self.account_view(cx)
        {
            // An anonymous-disallowed share failed while no ready official grant
            // existed; if the official account is now ready, repeat resumes it
            // directly without navigating away to Settings.
            if finished && anonymous_disallowed && account.status.state == AccountState::Ready {
                return;
            }
            let entry = crate::account::AccountEntry::for_view(account);
            self.open_account(entry, window, cx);
            return;
        }
        self.open_sharing_setup(Some(id), window, cx);
        if let Some(ShareAuthorization::SelfHosted { relay_url }) = authorization {
            self.authorize_relay(relay_url, window, cx);
        }
    }

    pub fn authorize_relay(
        &mut self,
        relay_url: String,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        let Runtime::Native(session) = &self.runtime else {
            return;
        };
        let model = session.model(cx);
        if model.setup_pending() || !model.setup.can_configure() {
            return;
        }
        if let Some(Overlay::SharingSetup(_, dialog)) =
            self.overlays.last().map(|frame| &frame.content)
        {
            let dialog = dialog.clone();
            dialog.update(cx, |dialog, cx| {
                dialog.prepare_relay_authorization(relay_url, cx);
            });
            cx.notify();
            return;
        }
        self.network_ui.clear_transient();
        let dialog = self.open_setup_dialog(
            SharingSetupTarget::Defaults,
            SetupPage::Relay(RelayOperation::AuthorizeDevice),
            Some(relay_url),
            window,
            cx,
        );
        dialog.update(cx, SetupDialog::submit);
        cx.notify();
    }

    pub fn open_setup_modal(
        &mut self,
        page: SetupPage,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        self.network_ui.clear_transient();
        if let Runtime::Native(session) = &self.runtime {
            session.controller(cx).refresh_preferences();
        }
        self.open_setup_dialog(SharingSetupTarget::Defaults, page, None, window, cx);
    }

    pub fn resume_paused_relay_setup(&mut self, window: &mut Window, cx: &mut Context<Self>) {
        if self.network_settings_busy(cx) {
            return;
        }
        let Runtime::Native(session) = &self.runtime else {
            return;
        };
        let (setup_id, operation, relay_url) = {
            let model = session.model(cx);
            let Some(paused) = super::settings_paused_pairing(model) else {
                return;
            };
            let Some(operation) = paused.resumable_operation else {
                return;
            };
            let setup_id = model.setup.context().map_or_default(|ctx| ctx.id.clone());
            (setup_id, operation, paused.relay_url.to_owned())
        };
        self.network_ui.clear_transient();
        session.controller(cx).refresh_preferences();
        tracing::info!(
            event = "desktop.paused_setup_resumed",
            session = std::process::id(),
            setup_id = %setup_id,
            operation = ?operation,
        );
        // Reopen the concrete relay form directly rather than routing through
        // `open_sharing_setup`, so a race with settlement cannot fall back to
        // a redundant Selection modal on top of Network Settings.
        self.open_setup_dialog(
            SharingSetupTarget::Defaults,
            SetupPage::Relay(operation),
            Some(relay_url),
            window,
            cx,
        );
    }

    pub fn open_sharing_setup(
        &mut self,
        id: Option<usize>,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        self.network_ui.clear_transient();
        let Runtime::Native(session) = &self.runtime else {
            return;
        };
        session.controller(cx).refresh_preferences();
        let model = session.model(cx).clone();
        let id = id.or_else(|| {
            let context = model.live_setup()?;
            self.shares
                .iter()
                .find(|share| {
                    !share.finished()
                        && matches!(&share.source, ShareSource::Native { operation_id } if operation_id == &context.operation_id)
                })
                .map(|share| share.id)
        });
        let operation = id.and_then(|id| self.native_operation(id)).unwrap_or("");
        let current = model
            .live_setup()
            .filter(|context| operation.is_empty() || context.operation_id == operation);
        let target = id.map_or(SharingSetupTarget::Defaults, |id| {
            if model.waits_for_official_authorization(operation) {
                SharingSetupTarget::SwitchRelay(id)
            } else {
                SharingSetupTarget::RecoverShare(id)
            }
        });
        let waits_frontend = !operation.is_empty()
            && matches!(
                crate::live::host_share_state(&model, operation),
                Some(windshare_host::ShareState::AwaitingConfiguration {
                    blocking: windshare_host::CreationBlock {
                        reason: windshare_host::BlockingReason::FrontendRequired,
                        ..
                    },
                    ..
                })
            );
        let (page, relay_url) = if !model.setup_pending()
            && let Some(context) = current
            && let Some(relay_operation) = context.relay_operation
            && !context.relay_url.is_empty()
        {
            (
                SetupPage::Relay(relay_operation),
                Some(context.relay_url.clone()),
            )
        } else if waits_frontend {
            (SetupPage::ReceiverSite, None)
        } else {
            (SetupPage::Selection, None)
        };
        self.open_setup_dialog(target, page, relay_url, window, cx);
    }

    pub fn return_to_sharing_setup(&mut self, window: &mut Window, cx: &mut Context<Self>) {
        let Runtime::Native(session) = &self.runtime else {
            return;
        };
        let model = session.model(cx);
        let Some(context) = model.live_setup().cloned() else {
            return;
        };
        let id = self.shares.iter().find_map(|share| {
            (matches!(&share.source, ShareSource::Native { operation_id } if operation_id == &context.operation_id)
                && !share.finished())
                .then_some(share.id)
        });
        tracing::info!(
            event = "desktop.setup_returned",
            setup_id = %context.id,
            operation_id = %context.operation_id,
            share_id = ?id
        );
        self.open_sharing_setup(id, window, cx);
    }

    fn save_preview_relay(&mut self, relay: String, window: &mut Window, cx: &mut Context<Self>) {
        let Runtime::Preview(preview) = &mut self.runtime else {
            return;
        };
        let enabled = !preview.preferences.at_capacity;
        if let Some(existing) = preview
            .preferences
            .relays
            .iter_mut()
            .find(|item| item.url == relay)
        {
            existing.enabled = enabled;
        } else {
            preview.preferences.relays.push(SavedRelay {
                url: relay,
                enabled,
                console_url: None,
                offered_frontend: None,
            });
        }
        preview.preferences.at_capacity = preview
            .preferences
            .relays
            .iter()
            .filter(|item| item.enabled)
            .count()
            >= MAX_ACTIVE_RELAYS;
        let toast = if enabled {
            Text::RelayConnected
        } else {
            Text::RelaySavedInactive
        };
        if let Some(Overlay::SharingSetup(_, dialog)) =
            self.overlays.last().map(|frame| &frame.content)
        {
            dialog.update(cx, |dialog, cx| dialog.clear_access_key(cx));
        }
        self.close_overlay(window, cx);
        self.notify(toast, cx);
    }

    fn save_preview_frontend(
        &mut self,
        frontend: String,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        let Runtime::Preview(preview) = &mut self.runtime else {
            return;
        };
        if frontend == preview.preferences.frontend {
            return;
        }
        preview.preferences.frontend = frontend;
        preview.preferences.custom_frontend = true;
        self.close_overlay(window, cx);
        self.notify(Text::FrontendSaved, cx);
    }

    pub fn resume_native_share(&self, id: usize, cx: &App) {
        if let Runtime::Native(session) = &self.runtime
            && let Some(id) = self.native_operation(id)
        {
            session.controller(cx).resume(id);
        }
    }

    pub fn use_saved_settings(&self, id: usize, cx: &App) {
        if let Runtime::Native(session) = &self.runtime
            && let Some(id) = self.native_operation(id)
        {
            session.controller(cx).use_saved_settings(id);
        }
    }

    pub fn cancel_sharing_setup(&mut self, cx: &mut Context<Self>) {
        let Runtime::Native(session) = &self.runtime else {
            return;
        };
        let store = session.host.read(cx);
        if store.selection_disabled() {
            return;
        }
        let Some(setup_id) = store.model().setup.context().map(|ctx| ctx.id.clone()) else {
            return;
        };
        let retry_revocation = store.model().setup.can_retry_revocation();
        let host = session.host.clone();
        if host.update(cx, |host, cx| host.cancel_setup(&setup_id, cx)) {
            tracing::info!(
                event = "desktop.network_setup_cancel_requested",
                session = std::process::id(),
                setup_id = %setup_id,
                retry_revocation,
            );
            self.network_ui.inline_request_id = Some(setup_id);
        }
    }

    pub fn guest_sharing_setup(&mut self, cx: &mut Context<Self>) {
        let Runtime::Native(session) = &self.runtime else {
            return;
        };
        let store = session.host.read(cx);
        if store.selection_disabled() {
            return;
        }
        let Some(setup_id) = store.model().setup.context().map(|ctx| ctx.id.clone()) else {
            return;
        };
        let host = session.host.clone();
        if host.update(cx, |host, cx| host.guest_setup(&setup_id, cx)) {
            self.network_ui.inline_request_id = Some(setup_id);
        }
    }

    pub(crate) fn observe_active_network_setup(&mut self, cx: &App) {
        if self.page != Page::Settings || self.settings_section != SettingsSection::Network {
            return;
        }
        if let Runtime::Native(session) = &self.runtime
            && let Some(setup_id) = self.network_ui.observe_active_setup(session.model(cx))
        {
            tracing::info!(
                event = "desktop.network_setup_observed",
                session = std::process::id(),
                setup_id,
            );
        }
    }
}
