use super::{
    AccountDialog, AccountDialogEvent, AccountEntry, AccountFormError, AccountOrigin, AccountPage,
    AccountSource, PreviewAccountEdit, RegistrationIntent, can_register_account,
};
use crate::{
    desktop::Desktop,
    flow_state::{CopyFeedback, CopyTarget},
    live::Runtime,
    localization::Text,
    model::{Overlay, Page, SettingsSection},
};
use gpui::{App, ClipboardItem, Context, Window, prelude::*};
use windshare_host::{AccountCommand, AccountView};

impl Desktop {
    pub(crate) fn account_view<'a>(&'a self, cx: &'a App) -> Option<&'a AccountView> {
        match &self.runtime {
            Runtime::Native(session) => session.model(cx).account.as_ref(),
            Runtime::Preview(preview) => Some(&preview.account),
        }
    }

    pub(super) fn account_busy(&self, cx: &App) -> bool {
        match &self.runtime {
            Runtime::Native(session) => session.model(cx).account_busy(),
            Runtime::Preview(preview) => preview.account.busy(),
        }
    }

    pub(super) fn account_registering(&self, cx: &App) -> bool {
        match &self.runtime {
            Runtime::Native(session) => session.model(cx).in_flight_registration_id().is_some(),
            Runtime::Preview(preview) => preview.account.busy(),
        }
    }

    pub(super) fn account_inline_feedback(
        &self,
        cx: &App,
    ) -> Option<Result<Text, AccountFormError>> {
        let Runtime::Native(session) = &self.runtime else {
            return None;
        };
        self.account_ui.inline_feedback(session.model(cx))
    }

    pub(crate) fn open_account(
        &mut self,
        entry: AccountEntry,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        let Some(view) = self.account_view(cx) else {
            return;
        };
        // A host update can replace an offer between render and click. Never
        // reinterpret a click as whichever action became primary in the meantime.
        if !entry.available(view) {
            tracing::debug!(
                event = "desktop.account_entry_superseded",
                session = std::process::id(),
                ?entry,
                state = ?view.status.state,
                recovery = ?view.status.recovery,
            );
            cx.notify();
            return;
        }
        if entry == AccountEntry::Overview {
            self.select_settings_section(SettingsSection::Account, window, cx);
            return;
        }
        self.open_account_modal(entry.page(), window, cx);
    }

    pub fn open_account_modal(
        &mut self,
        page: AccountPage,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        let (source, initial_error) = match &self.runtime {
            Runtime::Native(session) => {
                if session.model(cx).account.is_none() {
                    return;
                }
                session.controller(cx).reload_account_selection();
                let handoff = self.account_ui.prepare_modal(page, session.model(cx));
                if let Some(ref handoff) = handoff {
                    tracing::info!(
                        event = "desktop.account_request_attached",
                        session = std::process::id(),
                        request_id = handoff.request_id,
                        surface = "modal",
                    );
                }
                (
                    AccountSource::Native(session.host.clone()),
                    handoff.map(|handoff| handoff.error),
                )
            }
            Runtime::Preview(preview) => {
                self.account_ui.clear();
                (
                    AccountSource::Preview(Box::new(preview.account.clone())),
                    None,
                )
            }
        };
        let origin =
            if self.page == Page::Settings && self.settings_section == SettingsSection::Account {
                AccountOrigin::Settings
            } else {
                AccountOrigin::Standalone
            };
        let scope = cx.focus_handle();
        let dialog = cx.new(|cx| {
            AccountDialog::new(
                page,
                source,
                origin,
                initial_error,
                scope.clone(),
                window,
                cx,
            )
        });
        let initial_focus = dialog.read(cx).focus_target(cx);
        let subscription = cx.subscribe_in(&dialog, window, |this, dialog, event, window, cx| {
            this.handle_account_dialog_event(dialog, event, window, cx);
        });
        self.open_scoped_overlay(
            Overlay::Account(dialog),
            scope,
            &initial_focus,
            Some(subscription),
            window,
            cx,
        );
    }

    fn is_top_account_dialog(&self, dialog: &gpui::Entity<AccountDialog>) -> bool {
        matches!(
            self.overlays.last().map(|frame| &frame.content),
            Some(Overlay::Account(top)) if top == dialog
        )
    }

    fn handle_account_dialog_event(
        &mut self,
        dialog: &gpui::Entity<AccountDialog>,
        event: &AccountDialogEvent,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        if !self.is_top_account_dialog(dialog) {
            tracing::debug!(
                event = "desktop.account_dialog_event_ignored",
                session = std::process::id(),
                overlay_depth = self.overlays.len(),
            );
            return;
        }
        match event {
            AccountDialogEvent::Completed(toast) => {
                self.close_overlay(window, cx);
                if let Some(message) = toast {
                    self.notify(*message, cx);
                }
            }
            AccountDialogEvent::PreviewEdit(edit) => {
                self.apply_preview_account_edit(edit.clone(), window, cx);
            }
            AccountDialogEvent::Close => self.close_overlay(window, cx),
            AccountDialogEvent::ReloadSelection => self.reload_account_selection(cx),
            AccountDialogEvent::PageChanged | AccountDialogEvent::FocusChanged => {
                let focus = dialog.read(cx).focus_target(cx);
                window.focus(&focus, cx);
            }
        }
        cx.notify();
    }

    pub(crate) fn register_account(&mut self, cx: &mut Context<Self>) {
        if let Some(view) = self.account_view(cx)
            && can_register_account(view, self.account_busy(cx))
            && let Runtime::Native(session) = &self.runtime
        {
            let host = session.host.clone();
            let command = RegistrationIntent::for_view(view).command();
            let request_id = host.update(cx, |host, cx| host.submit_account(command, cx));
            self.account_ui.track_registration(request_id);
            cx.notify();
        }
    }

    pub(crate) fn reload_account_selection(&self, cx: &App) {
        if let Runtime::Native(session) = &self.runtime {
            session.controller(cx).reload_account_selection();
        }
    }

    pub(crate) fn refresh_account(&mut self, cx: &mut Context<Self>) {
        if let Some(view) = self.account_view(cx)
            && !self.account_busy(cx)
            && let Runtime::Native(session) = &self.runtime
        {
            let host = session.host.clone();
            let Some(device) = view.status.selected().cloned() else {
                return;
            };
            let request_id = host.update(cx, |host, cx| {
                host.submit_account(AccountCommand::Refresh, cx)
            });
            self.account_ui.track_refresh(request_id, device);
            cx.notify();
        }
    }

    pub(crate) fn observe_account_overlay_dismissed(&mut self, cx: &App) {
        let Runtime::Native(session) = &self.runtime else {
            return;
        };
        let settings_visible = self.page == Page::Settings
            && self.settings_section == SettingsSection::Account
            && self.overlays.is_empty();
        if let Some(request_id) = self
            .account_ui
            .observe_overlay_dismissed(session.model(cx), settings_visible)
        {
            tracing::info!(
                event = "desktop.account_request_observed",
                session = std::process::id(),
                request_id,
                settings_visible,
            );
        }
    }

    pub(crate) fn sync_account_settings_route(&mut self, cx: &App) {
        let Runtime::Native(session) = &self.runtime else {
            self.account_ui.clear();
            return;
        };
        let on_account_settings =
            self.page == Page::Settings && self.settings_section == SettingsSection::Account;
        let model = session.model(cx);
        if on_account_settings {
            if let Some(request_id) = self.account_ui.enter_settings(model) {
                tracing::info!(
                    event = "desktop.account_request_attached",
                    session = std::process::id(),
                    request_id,
                    surface = "settings",
                );
            }
        } else if let Some(request_id) = self.account_ui.leave_settings(model) {
            tracing::info!(
                event = "desktop.account_request_backgrounded",
                session = std::process::id(),
                request_id,
            );
        }
    }

    fn apply_preview_account_edit(
        &mut self,
        edit: PreviewAccountEdit,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        let Runtime::Preview(preview) = &mut self.runtime else {
            return;
        };
        let toast = match edit {
            PreviewAccountEdit::Nickname(nickname) => {
                preview.account.status.profile.nickname = Some(windshare_host::Nickname {
                    value: nickname,
                    next_change_at: 0,
                });
                Text::NicknameSaved
            }
            PreviewAccountEdit::Credentials(username) => {
                preview.account.status.username = username;
                Text::AccountLoginSaved
            }
            PreviewAccountEdit::Login(username) => {
                preview.account.status.username = username;
                Text::AccountSignedIn
            }
            PreviewAccountEdit::ProfileEmail(email) => {
                preview.account.status.profile.email = email;
                Text::ProfileEmailSaved
            }
        };
        self.close_overlay(window, cx);
        self.notify(toast, cx);
    }

    pub(crate) fn copy_account_uid(&mut self, cx: &Context<Self>) {
        let Some(uid) = self
            .account_view(cx)
            .and_then(|view| view.status.selected())
            .map(|device| device.account.clone())
        else {
            return;
        };
        cx.write_to_clipboard(ClipboardItem::new_string(uid));
        let revision = self.next_operation();
        self.copy_feedback = CopyFeedback::Copied {
            target: CopyTarget::AccountUid,
            revision,
        };
        tracing::info!(
            event = "account.uid_copied",
            session = std::process::id(),
            operation = revision,
        );
        Self::schedule_copy_feedback_reset(revision, cx);
    }

    pub(crate) fn sync_account_view_visibility(&self, window: &Window, cx: &App) {
        if let Runtime::Native(session) = &self.runtime {
            let viewing_page = self.page == Page::Settings
                && self.settings_section == SettingsSection::Account
                && self.overlays.is_empty();
            let viewing_overlay = self.overlays.last().is_some_and(|frame| {
                matches!(
                    &frame.content,
                    Overlay::Account(dialog) if dialog.read(cx).page() == AccountPage::Overview
                )
            });
            session.controller(cx).set_account_view_visible(
                window.is_visible()
                    && (viewing_page || viewing_overlay)
                    && self
                        .account_view(cx)
                        .is_some_and(|view| view.status.selected().is_some()),
            );
        }
    }
}
