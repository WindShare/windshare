use super::{
    preview_model::file_preview_capability, progress_motion::STATUSBAR_REVEAL_DELAY,
    state::PendingResumeTarget,
};
use crate::{
    desktop::Desktop,
    live::Runtime,
    localization::{Text, language},
    model::{Action, Page},
    preferences::{DownloadDirectorySettings, ReceiveConnectivitySettings},
};
use gpui::{Context, Focusable, PromptButton, PromptLevel, Window};
use std::{path::Path, time::Instant};
use windshare_host::{
    Model, ReceiveBrowseInput, ReceiveDownloadInput, ReceiveOpenInput, ReceivePreviewMode,
    ReceiveSelection, ReceiveSession, ReceiveSessionState, ReceiveTransferKind,
};
use windshare_ui::Icon;

impl Desktop {
    pub fn open_native_receive_link(&self, window: &mut Window, cx: &mut Context<Self>) {
        let url = self.link_input.read(cx).value().trim().to_owned();
        if url.is_empty() {
            let focus = self.link_input.read(cx).focus_handle(cx);
            window.focus(&focus, cx);
            return;
        }
        let key_value = self.receive_ui.key_input.read(cx).value().trim().to_owned();
        let separate_key = (!key_value.is_empty()).then_some(key_value);
        let connectivity = cx.global::<ReceiveConnectivitySettings>().choice.to_host();
        let Runtime::Native(session) = &self.runtime else {
            return;
        };
        let needs_key = session
            .model(cx)
            .receive_session
            .as_ref()
            .is_some_and(|s| s.state == ReceiveSessionState::NeedsKey);
        if needs_key && separate_key.is_none() {
            let focus = self.receive_ui.key_input.read(cx).focus_handle(cx);
            window.focus(&focus, cx);
            return;
        }
        let host = session.host.clone();
        host.update(cx, |store, cx| {
            store.receive_open(
                ReceiveOpenInput {
                    url,
                    separate_key,
                    connectivity,
                },
                cx,
            );
        });
        self.focus_task(window, cx);
    }

    pub fn on_receive_link_edited(&self, cx: &mut Context<Self>) {
        self.clear_native_receive_open_error(cx);
        if !self.receive_ui.key_input.read(cx).value().is_empty() {
            self.receive_ui
                .key_input
                .update(cx, |input, cx| input.set_value("", cx));
        }
        if let Runtime::Native(session) = &self.runtime
            && session
                .model(cx)
                .receive_session
                .as_ref()
                .is_some_and(|s| s.state == ReceiveSessionState::NeedsKey)
        {
            let host = session.host.clone();
            host.update(cx, |store, cx| {
                store.receive_close_session(cx);
            });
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
        if !self.runtime.is_preview() {
            self.reset_native_receive(window, cx);
            self.receive_ui.set_pending_resume(target);
        }
        cx.notify();
    }

    pub fn reset_native_receive(&mut self, window: &mut Window, cx: &mut Context<Self>) {
        if let Runtime::Native(session) = &self.runtime {
            let host = session.host.clone();
            host.update(cx, |store, cx| {
                store.receive_close_session(cx);
            });
        }
        self.receive_ui.clear_preview(Some(window), cx);
        self.close_receive_preview_overlay_if_open(window, cx);
        let _ = self.receive_ui.sync_session(None);
        self.link_input
            .update(cx, |input, cx| input.set_value("", cx));
        self.receive_ui
            .key_input
            .update(cx, |input, cx| input.set_value("", cx));
        let focus = self.link_input.read(cx).focus_handle(cx);
        window.focus(&focus, cx);
    }

    pub fn clear_native_receive_open_error(&self, cx: &mut Context<Self>) {
        if let Runtime::Native(session) = &self.runtime
            && session.model(cx).receive_open_error.is_some()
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
        let session_changed = self
            .receive_ui
            .sync_session(curr_session.map(|s| s.session_id.as_str()));
        self.sync_browse_loading_indicator(curr_session, cx);
        self.receive_ui
            .transfer_motion
            .sync(&current.receives, Instant::now());
        self.sync_statusbar_receive_indicator(current, cx);
        self.receive_ui
            .prune_pending_entry_downloads(current.revision);
        self.receive_ui.undismiss_active_dock_transfers(current);
        self.receive_ui
            .reconcile_inline_transfer_op(previous, current);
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
        }
        if session_changed || location_changed || session_unavailable {
            self.receive_ui.clear_preview(Some(window), cx);
            self.close_receive_preview_overlay_if_open(window, cx);
        }

        // Speculatively preview small still single-photo shares (<= 4 MiB) once on load,
        // yielding immediately if an inline download is already active or started.
        if let Some(session) = curr_session
            && session.state == ReceiveSessionState::Connected
            && let Some(single) = session.single_file.as_ref()
            && self.receive_ui.active_preview.is_none()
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

        // Focus the separate decryption key field automatically when the host asks for it.
        if self.page == Page::Receive
            && curr_session.is_some_and(|s| s.state == ReceiveSessionState::NeedsKey)
            && prev_state != Some(ReceiveSessionState::NeedsKey)
        {
            let key_focus = self.receive_ui.key_input.read(cx).focus_handle(cx);
            window.focus(&key_focus, cx);
        }

        // Clear guided resume context once its target is gone, active, or completed,
        // and focus the resume action once when the matching share connects.
        if let Some(target) = self.receive_ui.pending_resume.clone() {
            let still_waiting = current.receives.iter().any(|transfer| {
                transfer.operation_id == target.operation_id
                    && !transfer.is_active()
                    && transfer.state != windshare_host::ReceiveTransferState::Completed
            });
            if !still_waiting {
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
        self.receive_ui.clear_preview(Some(window), cx);
        self.close_receive_preview_overlay_if_open(window, cx);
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
        self.receive_ui.clear_preview(Some(window), cx);
        self.close_receive_preview_overlay_if_open(window, cx);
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
        self.receive_ui.clear_preview(Some(window), cx);
        self.close_receive_preview_overlay_if_open(window, cx);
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

    pub(super) fn download_explorer_selection(
        &mut self,
        session_id: String,
        scope_path: Option<String>,
        scope_name: Option<String>,
        cx: &mut Context<Self>,
    ) {
        let (selection, display_name, display_kind, single_path) =
            match self.receive_ui.build_selection() {
                Some(built) => (
                    built.selection,
                    built.display_name,
                    built.display_kind,
                    built.single_canonical_path,
                ),
                None => match scope_path {
                    Some(path) => (
                        ReceiveSelection::Paths(vec![path]),
                        scope_name,
                        Some(ReceiveTransferKind::Directory),
                        None,
                    ),
                    None => (ReceiveSelection::All, scope_name, None, None),
                },
            };
        self.receive_ui.clear_selection();
        let revision = self.native_host_revision(cx);
        let op_id = self.start_native_receive_download(
            session_id,
            selection,
            display_name,
            display_kind,
            false,
            cx,
        );
        if let (Some(path), Some(_)) = (single_path, op_id) {
            self.receive_ui.mark_entry_download_pending(path, revision);
        }
    }

    pub(super) fn start_entry_quick_download(
        &mut self,
        session_id: String,
        canonical_path: String,
        display_name: String,
        kind: ReceiveTransferKind,
        cx: &mut Context<Self>,
    ) {
        if self.is_native_entry_downloading(&canonical_path, cx) {
            return;
        }
        let revision = self.native_host_revision(cx);
        let op_id = self.start_native_receive_download(
            session_id,
            ReceiveSelection::Paths(vec![canonical_path.clone()]),
            Some(display_name),
            Some(kind),
            false,
            cx,
        );
        if op_id.is_some() {
            self.receive_ui
                .mark_entry_download_pending(canonical_path, revision);
        }
    }

    pub(super) fn resume_entry_transfer(
        &mut self,
        operation_id: &str,
        canonical_path: &str,
        cx: &mut Context<Self>,
    ) {
        let revision = self.native_host_revision(cx);
        self.receive_ui
            .mark_entry_download_pending(canonical_path.to_owned(), revision);
        self.receive_ui.undismiss_dock_transfer(operation_id);
        self.resume_native_receive(operation_id, cx);
        cx.notify();
    }

    pub(super) fn redownload_entry_transfer(
        &mut self,
        operation_id: &str,
        canonical_path: &str,
        cx: &mut Context<Self>,
    ) {
        let revision = self.native_host_revision(cx);
        self.receive_ui
            .mark_entry_download_pending(canonical_path.to_owned(), revision);
        self.receive_ui.undismiss_dock_transfer(operation_id);
        self.redownload_native_receive(operation_id, cx);
        cx.notify();
    }

    pub(super) fn resume_retained_from_stage(
        &mut self,
        operation_id: &str,
        inline: bool,
        cx: &mut Context<Self>,
    ) {
        self.receive_ui.clear_pending_resume_for(operation_id);
        self.resume_native_receive(operation_id, cx);
        if inline {
            self.receive_ui.inline_transfer_op = Some(operation_id.to_owned());
        } else {
            self.receive_ui.undismiss_dock_transfer(operation_id);
        }
        cx.notify();
    }

    pub(super) fn start_native_receive_download(
        &mut self,
        session_id: String,
        selection: ReceiveSelection,
        display_name: Option<String>,
        display_kind: Option<ReceiveTransferKind>,
        inline: bool,
        cx: &mut Context<Self>,
    ) -> Option<String> {
        // Yield any in-flight speculative preview so the user's explicit download
        // immediately gets full P2P and relay priority; already-decoded images stay visible.
        self.receive_ui.cancel_loading_preview(None, cx);
        let destination = cx.global::<DownloadDirectorySettings>().display_path();
        let connectivity = cx.global::<ReceiveConnectivitySettings>().choice.to_host();
        let Runtime::Native(session) = &self.runtime else {
            return None;
        };
        let host = session.host.clone();
        let op_id = host.update(cx, |store, cx| {
            store.receive_download(
                ReceiveDownloadInput {
                    session_id,
                    destination,
                    selection,
                    display_name,
                    display_kind,
                    connectivity: Some(connectivity),
                },
                cx,
            )
        });
        if let Some(ref op_id) = op_id {
            if inline {
                self.receive_ui.inline_transfer_op = Some(op_id.clone());
            } else {
                self.receive_ui.undismiss_dock_transfer(op_id);
                if self.page != Page::Receive {
                    self.notify_with_action(
                        Text::DownloadStartedToast,
                        Some((
                            Text::ViewTransfers,
                            Icon::Activity,
                            Action::Navigate(Page::Transfers),
                        )),
                        cx,
                    );
                }
            }
            cx.notify();
        }
        op_id
    }

    pub fn pause_native_receive(&self, operation_id: &str, cx: &mut Context<Self>) {
        if let Runtime::Native(session) = &self.runtime {
            let host = session.host.clone();
            host.update(cx, |store, cx| store.receive_pause(operation_id, cx));
        }
    }

    pub fn resume_native_receive(&mut self, operation_id: &str, cx: &mut Context<Self>) {
        self.receive_ui.clear_pending_resume_for(operation_id);
        let connectivity = cx.global::<ReceiveConnectivitySettings>().choice.to_host();
        if let Runtime::Native(session) = &self.runtime {
            let host = session.host.clone();
            host.update(cx, |store, cx| {
                store.receive_resume(operation_id, Some(connectivity), cx);
            });
        }
    }

    pub fn redownload_native_receive(&self, operation_id: &str, cx: &mut Context<Self>) {
        let connectivity = cx.global::<ReceiveConnectivitySettings>().choice.to_host();
        if let Runtime::Native(session) = &self.runtime {
            let host = session.host.clone();
            host.update(cx, |store, cx| {
                store.receive_redownload(operation_id, Some(connectivity), cx);
            });
        }
    }

    pub fn confirm_discard_native_receive(
        &mut self,
        operation_id: &str,
        has_reusable_progress: bool,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        if !has_reusable_progress {
            self.discard_native_receive(operation_id, cx);
            return;
        }
        let locale = language(cx);
        let op_id = operation_id.to_owned();
        let answer = window.prompt(
            PromptLevel::Warning,
            locale.text(Text::DiscardConfirmTitle),
            Some(locale.text(Text::DiscardConfirmDetail)),
            &[
                PromptButton::Cancel(locale.text(Text::Cancel).into()),
                PromptButton::Other(locale.text(Text::DiscardConfirmAction).into()),
            ],
            cx,
        );
        cx.spawn_in(window, async move |view, cx| {
            if answer.await == Ok(1) {
                let _ = view.update(cx, |this, cx| {
                    this.discard_native_receive(&op_id, cx);
                });
            }
        })
        .detach();
    }

    pub fn discard_native_receive(&mut self, operation_id: &str, cx: &mut Context<Self>) {
        self.receive_ui.clear_pending_resume_for(operation_id);
        if let Runtime::Native(session) = &self.runtime {
            let host = session.host.clone();
            host.update(cx, |store, cx| store.receive_discard(operation_id, cx));
        }
    }

    pub fn dismiss_native_receive(&self, operation_id: &str, cx: &mut Context<Self>) {
        if let Runtime::Native(session) = &self.runtime {
            let host = session.host.clone();
            host.update(cx, |store, cx| store.receive_dismiss(operation_id, cx));
        }
    }

    pub fn clear_completed_native_receives(&self, cx: &mut Context<Self>) {
        if let Runtime::Native(session) = &self.runtime {
            let host = session.host.clone();
            host.update(cx, crate::live::HostStore::receive_clear_completed);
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

    pub(crate) fn handle_receive_explorer_key(
        &mut self,
        key: &gpui::Keystroke,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) -> bool {
        if self.page != Page::Receive || !self.overlays.is_empty() {
            return false;
        }
        let Some((_, session)) = self.active_native_explorer_session(cx) else {
            return false;
        };
        let session_id = session.session_id.clone();
        let state = session.state;
        let can_browse = session.can_browse();
        let can_select = session.can_download();
        let loading = session.is_loading_page();
        let breadcrumbs_len = session.breadcrumbs.len();
        let page_index = session.page_index;
        let entries = session.entries.clone();
        let ancestry = session.ancestry_ids();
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
            if can_browse && breadcrumbs_len > 1 && !loading {
                self.browse_native_breadcrumb(session_id, breadcrumbs_len - 2, window, cx);
                return true;
            }
            return false;
        }
        if (no_mods && key.key == "f5") || (command && key.key == "r") {
            if state == ReceiveSessionState::Connected && !loading {
                self.browse_native_page(session_id, page_index, true, window, cx);
                return true;
            }
            return false;
        }
        if command && key.key == "a" {
            if can_select && !entries.is_empty() {
                self.receive_ui.select_page(&entries, &ancestry);
                cx.notify();
                return true;
            }
            return false;
        }
        if no_mods && key.key == "escape" && !self.receive_ui.selection_summary().is_empty() {
            self.receive_ui.clear_selection();
            cx.notify();
            return true;
        }
        false
    }

    pub fn reveal_received_path(&mut self, target: &str, cx: &mut Context<Self>) {
        let path = Path::new(target);
        if path.is_file() {
            cx.reveal_path(path);
        } else if path.is_dir() {
            cx.open_with_system(path);
        } else if let Some(parent) = path.parent().filter(|dir| dir.is_dir()) {
            cx.open_with_system(parent);
        } else {
            self.notify(Text::SavedFolderUnavailable, cx);
        }
    }
}
