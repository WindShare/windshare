use super::{
    classify_native_receive_stage,
    preview_model::file_preview_capability,
    progress_motion::STATUSBAR_REVEAL_DELAY,
    selection::MAX_SELECTION_RULE_OVERRIDES,
    state::{PendingResumeTarget, SelectionAction},
};
use crate::{
    desktop::Desktop,
    feedback::ErrorScope,
    flow_state::{LinkFeedback, ReceiveFlow},
    live::Runtime,
    localization::Text,
    model::{Action, Page},
    preferences::ReceiveConnectivitySettings,
};
use gpui::{Context, Entity, Focusable, Window};
use std::{sync::Arc, time::Instant};
use windshare_host::{
    Model, PickupCode, PickupEntry, PickupInputKind, ReceiveBrowseInput, ReceiveOpenInput,
    ReceivePreviewMode, ReceiveSession, ReceiveSessionState,
};
use windshare_ui::{Input, InputEvent};

impl Desktop {
    pub fn open_native_receive(&self, window: &mut Window, cx: &mut Context<Self>) {
        let Runtime::Native(session) = &self.runtime else {
            return;
        };
        let model = session.model(cx);
        let stage = classify_native_receive_stage(model.receive_session.as_ref());
        if !stage.is_link_entry()
            || model.receive_open_request.is_pending()
            || self.runtime.selection_disabled(cx)
        {
            return;
        }
        let value = self.link_input.read(cx).value();
        if value.is_empty() || self.receive_ui.pickup_kind == PickupInputKind::WrongLength {
            window.focus(&self.link_input.read(cx).focus_handle(cx), cx);
            return;
        }
        let connectivity = cx.global::<ReceiveConnectivitySettings>().choice.to_host();
        let input = if let Some(code) = PickupCode::from_input(value) {
            let entry = if model.preferences.custom_frontend {
                self.receive_ui.pickup_entry
            } else {
                PickupEntry::Configured
            };
            ReceiveOpenInput::Pickup {
                code,
                entry,
                connectivity,
            }
        } else {
            let key = self.receive_ui.key_input.read(cx).value();
            if model
                .receive_session
                .as_ref()
                .is_some_and(|s| s.state == ReceiveSessionState::NeedsKey)
                && key.is_empty()
            {
                window.focus(&self.receive_ui.key_input.read(cx).focus_handle(cx), cx);
                return;
            }
            ReceiveOpenInput::Link {
                url: value.to_owned(),
                separate_key: (!key.is_empty()).then(|| key.to_owned()),
                connectivity,
            }
        };
        session
            .host
            .clone()
            .update(cx, |store, cx| store.receive_open(input, cx));
        self.focus_task(window, cx);
    }

    pub fn switch_pickup_entry(&mut self, window: &mut Window, cx: &mut Context<Self>) {
        self.receive_ui.pickup_entry = match self.receive_ui.pickup_entry {
            PickupEntry::Configured => PickupEntry::Official,
            PickupEntry::Official => PickupEntry::Configured,
        };
        self.clear_native_receive_open_error(cx);
        self.dismiss_receive_entry_session(cx);
        window.focus(&self.link_input.read(cx).focus_handle(cx), cx);
        cx.notify();
    }

    pub fn retry_native_receive(&self, cx: &mut Context<Self>) {
        if let Runtime::Native(session) = &self.runtime
            && !session.model(cx).receive_open_request.is_pending()
            && let Some(failed) = &session.model(cx).receive_session
            && failed.state == ReceiveSessionState::Failed
        {
            let session_id = failed.session_id.clone();
            session.host.clone().update(cx, |store, cx| {
                store.receive_open(ReceiveOpenInput::Retry { session_id }, cx);
            });
        }
    }

    pub(crate) fn on_receive_link_entry_exit(&mut self, cx: &mut Context<Self>) {
        self.clear_error_for(ErrorScope::ClipboardPaste, "receive_link_entry_exited", cx);
    }

    pub(crate) fn on_receive_input(
        &mut self,
        field: &Entity<Input>,
        event: &InputEvent,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        match event {
            InputEvent::Submit => self.dispatch(Action::OpenPreview, window, cx),
            InputEvent::Pasted => {
                self.clear_error_for(ErrorScope::ClipboardPaste, "clipboard_pasted", cx);
            }
            InputEvent::DraftChanged => {}
            InputEvent::ValueChanged => {
                self.clear_error_for(ErrorScope::ClipboardPaste, "receive_input_edited", cx);
                self.clear_native_receive_open_error(cx);
                if field == &self.link_input {
                    self.on_receive_link_edited(cx);
                }
                cx.notify();
            }
        }
    }

    fn on_receive_link_edited(&mut self, cx: &mut Context<Self>) {
        if matches!(
            self.receive_flow,
            ReceiveFlow::Link {
                feedback: LinkFeedback::Invalid
            }
        ) {
            self.receive_flow = ReceiveFlow::default();
        }
        // An empty committed key may still have an in-progress draft for the old link.
        self.receive_ui
            .key_input
            .update(cx, |input, cx| input.set_value("", cx));
        if let Runtime::Native(session) = &self.runtime {
            let value = self.link_input.read(cx).value();
            let kind = PickupCode::input_kind(value);
            // Keep the chosen site through digit corrections, but not across
            // an intervening share link or an empty field.
            if kind == PickupInputKind::Other {
                self.receive_ui.pickup_entry = PickupEntry::Configured;
            }
            if kind == PickupInputKind::Complete && self.receive_ui.pickup_kind != kind {
                session.controller(cx).refresh_preferences();
            }
            self.receive_ui.pickup_kind = kind;
            self.dismiss_receive_entry_session(cx);
        }
    }

    fn dismiss_receive_entry_session(&self, cx: &mut Context<Self>) {
        if let Runtime::Native(session) = &self.runtime {
            let model = session.model(cx);
            if model.receive_session.as_ref().is_some_and(|s| {
                matches!(
                    s.state,
                    ReceiveSessionState::NeedsKey | ReceiveSessionState::PickupFailed
                )
            }) || (model.receive_open_request.is_pending() && model.receive_session.is_none())
            {
                session
                    .host
                    .clone()
                    .update(cx, crate::live::HostStore::receive_close_session);
            }
        }
    }

    pub fn open_receive_for_resume(
        &mut self,
        target: PendingResumeTarget,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        tracing::info!(
            event = "desktop.receive_guided_resume_started",
            session = std::process::id(),
            operation_id = %target.operation_id,
        );
        self.navigate(Page::Receive, window, cx);
        if !self.runtime.is_preview() && self.reset_native_receive(window, cx) {
            self.receive_ui.set_pending_resume(target);
        }
        cx.notify();
    }

    pub fn reset_native_receive(&mut self, window: &mut Window, cx: &mut Context<Self>) -> bool {
        if let Runtime::Native(session) = &self.runtime
            && !session
                .host
                .clone()
                .update(cx, crate::live::HostStore::receive_close_session)
        {
            return false;
        }
        self.clear_receive_preview(window, cx);
        let _ = self.receive_ui.sync_session(None);
        self.feedback.reset_receive_session();
        self.clear_error_for(ErrorScope::ReceiveSelection, "receive_reset", cx);
        self.link_input
            .update(cx, |input, cx| input.set_value("", cx));
        self.receive_ui
            .key_input
            .update(cx, |input, cx| input.set_value("", cx));
        let focus = self.link_input.read(cx).focus_handle(cx);
        window.focus(&focus, cx);
        true
    }

    fn clear_native_receive_open_error(&self, cx: &mut Context<Self>) {
        if let Runtime::Native(session) = &self.runtime
            && session.model(cx).receive_open_request.error().is_some()
        {
            let host = session.host.clone();
            host.update(cx, crate::live::HostStore::clear_receive_open_error);
        }
    }

    pub fn sync_native_receive_state(
        &mut self,
        previous: &Model,
        current: &Model,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        let prev_session = previous.receive_session.as_ref();
        let prev_state = prev_session.map(|s| s.state);
        let curr_session = current.receive_session.as_ref();
        if classify_native_receive_stage(prev_session).is_link_entry()
            && !classify_native_receive_stage(curr_session).is_link_entry()
        {
            self.on_receive_link_entry_exit(cx);
        }
        let session_changed = self
            .receive_ui
            .sync_session(curr_session.map(|s| s.session_id.as_str()));
        self.sync_browse_loading_indicator(curr_session, cx);
        self.receive_ui
            .transfer_motion
            .sync(&current.receives, Instant::now());
        if let Some(operation_id) = self.expanded_transfer.prune(&current.receives) {
            tracing::debug!(
                event = "desktop.transfer_details_pruned",
                operation_id = %operation_id,
            );
        }
        self.sync_statusbar_receive_indicator(current, cx);
        self.receive_ui
            .reconcile_transfer_bindings(previous, current);
        if let Some(session) = curr_session
            && session.single_file_source_changed
        {
            let has_inline_transfer = self
                .find_inline_single_file_transfer(current, session)
                .is_some();
            self.clear_non_ready_inline_receive_preview(has_inline_transfer, window, cx);
        }
        let location_changed = prev_session.map(|s| (&s.current_directory, s.page_index))
            != curr_session.map(|s| (&s.current_directory, s.page_index));
        let session_unavailable = curr_session.is_none_or(|s| {
            matches!(
                s.state,
                ReceiveSessionState::Stopped | ReceiveSessionState::Failed
            )
        });
        if session_unavailable {
            self.receive_ui.clear_selection();
            self.feedback
                .sync_selection(self.receive_ui.selection_identity());
        }
        if session_changed || location_changed || session_unavailable {
            self.clear_error_for(ErrorScope::ReceiveSelection, "receive_page_changed", cx);
            self.clear_receive_preview(window, cx);
        }

        // Speculatively preview small still single-photo shares (<= 4 MiB) once on load,
        // yielding immediately if an inline download is already active or started.
        if let Some(session) = curr_session
            && session.state == ReceiveSessionState::Connected
            && let Some(single) = session.single_file.as_ref()
            && !session.single_file_source_changed
            && self.receive_ui.active_preview().is_none()
            && self
                .find_inline_single_file_transfer(current, session)
                .is_none()
            && file_preview_capability(&single.name, single.size).is_auto_photo()
            && self
                .receive_ui
                .mark_auto_preview_attempted(&session.session_id, &single.node_id)
        {
            self.start_single_file_preview(
                session.session_id.clone(),
                single,
                ReceivePreviewMode::AutoPhoto,
                window,
                cx,
            );
        }

        // Once the host owns the authority, even a failed JOIN no longer
        // needs the original link, key, or one-time code in the form.
        if curr_session.is_some_and(|s| !s.share_id.is_empty())
            && prev_session.is_none_or(|s| s.share_id.is_empty())
        {
            self.link_input
                .update(cx, |input, cx| input.set_value("", cx));
        }
        if self.page == Page::Receive && prev_state != curr_session.map(|s| s.state) {
            match curr_session.map(|s| s.state) {
                Some(ReceiveSessionState::NeedsKey) => {
                    window.focus(&self.receive_ui.key_input.read(cx).focus_handle(cx), cx);
                }
                Some(ReceiveSessionState::PickupFailed) => {
                    window.focus(&self.link_input.read(cx).focus_handle(cx), cx);
                }
                _ => {}
            }
        }

        // Clear guided resume context once its target is gone, active, completed,
        // uncontinuable, or requires attention, and focus the resume action once
        // when the matching share connects.
        if let Some(target) = self.receive_ui.pending_resume.clone() {
            if !target.is_waiting_in(&current.receives) {
                self.receive_ui.clear_pending_resume();
            } else if self.page == Page::Receive
                && let Some(session) = curr_session
                && session.state == ReceiveSessionState::Connected
                && !target.share_instance.is_empty()
                && session.share_instance == target.share_instance
                && current.receives.iter().any(|transfer| {
                    transfer.operation_id == target.operation_id && transfer.can_resume
                })
                && self
                    .receive_ui
                    .mark_pending_resume_focused(&session.session_id)
            {
                window.focus(&self.receive_ui.resume_focus, cx);
            }
        }
    }

    pub(super) fn browse_native_directory(
        &mut self,
        session_id: String,
        directory_id: String,
        name: String,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        self.clear_receive_preview(window, cx);
        if let Runtime::Native(session) = &self.runtime {
            let host = session.host.clone();
            host.update(cx, |store, cx| {
                store.receive_browse(
                    ReceiveBrowseInput {
                        session_id,
                        directory_id: Some(directory_id),
                        name: Some(name),
                        ..Default::default()
                    },
                    cx,
                );
            });
        }
    }

    pub(super) fn browse_native_breadcrumb(
        &mut self,
        session_id: String,
        breadcrumb_index: usize,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        self.clear_receive_preview(window, cx);
        if let Runtime::Native(session) = &self.runtime {
            let host = session.host.clone();
            host.update(cx, |store, cx| {
                store.receive_browse(
                    ReceiveBrowseInput {
                        session_id,
                        breadcrumb_index: Some(breadcrumb_index),
                        ..Default::default()
                    },
                    cx,
                );
            });
        }
    }

    pub(super) fn browse_native_page(
        &mut self,
        session_id: String,
        page_index: u32,
        force_refresh: bool,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        self.clear_receive_preview(window, cx);
        if let Runtime::Native(session) = &self.runtime {
            let host = session.host.clone();
            host.update(cx, |store, cx| {
                store.receive_browse(
                    ReceiveBrowseInput {
                        session_id,
                        page_index,
                        force_refresh,
                        ..Default::default()
                    },
                    cx,
                );
            });
        }
    }

    pub(super) fn retry_native_browse(&self, session_id: String, cx: &mut Context<Self>) {
        if let Runtime::Native(session) = &self.runtime {
            let host = session.host.clone();
            host.update(cx, |store, cx| {
                store.receive_browse(
                    ReceiveBrowseInput {
                        session_id,
                        retry: true,
                        ..Default::default()
                    },
                    cx,
                );
            });
        }
    }

    pub(super) fn dismiss_native_page_error(&self, session_id: String, cx: &mut Context<Self>) {
        if let Runtime::Native(session) = &self.runtime {
            let host = session.host.clone();
            host.update(cx, |store, cx| {
                store.receive_dismiss_page_error(session_id, cx);
            });
        }
    }

    fn sync_browse_loading_indicator(
        &mut self,
        session: Option<&ReceiveSession>,
        cx: &Context<Self>,
    ) {
        let Some(session) = session.filter(|s| s.is_loading_page()) else {
            self.receive_ui.set_browse_loading_visible(false);
            return;
        };
        if session.entries.is_empty() {
            self.receive_ui.set_browse_loading_visible(true);
            return;
        }
        if self.receive_ui.browse_loading_visible() || self.receive_ui.has_browse_loading_timer() {
            return;
        }
        let timer = cx.spawn(async move |view, cx| {
            cx.background_executor()
                .timer(super::state::BROWSE_LOADING_REVEAL_DELAY)
                .await;
            let _ = view.update(cx, |this, cx| {
                this.receive_ui.set_browse_loading_visible(true);
                cx.notify();
            });
        });
        self.receive_ui.set_browse_loading_timer(timer);
    }

    fn sync_statusbar_receive_indicator(&mut self, model: &Model, cx: &Context<Self>) {
        let has_active = model
            .receives
            .iter()
            .any(windshare_host::ReceiveTransfer::is_active);
        if !has_active {
            self.receive_ui.set_statusbar_receive_visible(false);
            return;
        }
        if self.receive_ui.statusbar_receive_visible()
            || self.receive_ui.has_statusbar_receive_timer()
        {
            return;
        }
        let timer = cx.spawn(async move |view, cx| {
            cx.background_executor().timer(STATUSBAR_REVEAL_DELAY).await;
            let _ = view.update(cx, |this, cx| {
                this.receive_ui.set_statusbar_receive_visible(true);
                cx.notify();
            });
        });
        self.receive_ui.set_statusbar_receive_timer(timer);
    }

    pub(super) fn change_receive_selection(
        &mut self,
        session: &ReceiveSession,
        action: SelectionAction<'_>,
        cx: &mut Context<Self>,
    ) {
        if let Err(error) = self.receive_ui.change_selection(session, action) {
            tracing::debug!(
                event = "desktop.receive_selection_limit_exceeded",
                session_id = %session.session_id,
                page_index = session.page_index,
                target_selected = error.target_selected,
                required_rules = error.required_rules,
                limit = MAX_SELECTION_RULE_OVERRIDES,
            );
            let message = if error.target_selected {
                Text::ReceiveSelectionLimit
            } else {
                Text::ReceiveExclusionLimit
            };
            self.report_error(ErrorScope::ReceiveSelection, "selection_limit", message, cx);
            return;
        }
        self.clear_error_for(ErrorScope::ReceiveSelection, "selection_updated", cx);
        self.feedback
            .sync_selection(self.receive_ui.selection_identity());
        cx.notify();
    }

    pub(super) fn clear_receive_selection(&mut self, cx: &mut Context<Self>) {
        self.receive_ui.clear_selection();
        self.clear_error_for(ErrorScope::ReceiveSelection, "selection_cleared", cx);
        self.feedback
            .sync_selection(self.receive_ui.selection_identity());
        cx.notify();
    }

    pub(crate) fn dismiss_explorer_selection(&mut self, cx: &mut Context<Self>) -> bool {
        if self.page != Page::Receive
            || self.active_native_explorer_session(cx).is_none()
            || self.receive_ui.selection_summary().is_empty()
        {
            return false;
        }
        self.clear_receive_selection(cx);
        true
    }

    pub(crate) fn handle_receive_explorer_key(
        &mut self,
        key: &gpui::Keystroke,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) -> bool {
        if self.page != Page::Receive || !self.overlays.is_empty() {
            return false;
        }
        let Some((model, _)) = self.active_native_explorer_session(cx) else {
            return false;
        };
        let model = Arc::clone(model);
        let Some(session) = model.receive_session.as_ref() else {
            return false;
        };
        let no_mods = !key.modifiers.control
            && !key.modifiers.alt
            && !key.modifiers.platform
            && !key.modifiers.shift;
        let command = (key.modifiers.control || key.modifiers.platform)
            && !key.modifiers.alt
            && !key.modifiers.shift;

        if (no_mods && key.key == "backspace")
            || (key.modifiers.alt
                && !key.modifiers.control
                && !key.modifiers.platform
                && !key.modifiers.shift
                && key.key == "left")
        {
            if session.can_browse() && session.breadcrumbs.len() > 1 && !session.is_loading_page() {
                self.browse_native_breadcrumb(
                    session.session_id.clone(),
                    session.breadcrumbs.len() - 2,
                    window,
                    cx,
                );
                return true;
            }
            return false;
        }
        if (no_mods && key.key == "f5") || (command && key.key == "r") {
            if session.can_refresh_page() {
                self.browse_native_page(
                    session.session_id.clone(),
                    session.page_index,
                    true,
                    window,
                    cx,
                );
                return true;
            }
            return false;
        }
        if command && key.key == "a" {
            if session.can_download() && !session.entries.is_empty() {
                self.change_receive_selection(session, SelectionAction::SelectPage, cx);
                return true;
            }
            return false;
        }
        false
    }
}
