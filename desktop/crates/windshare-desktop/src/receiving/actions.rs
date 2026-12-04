use crate::{
    desktop::Desktop,
    live::Runtime,
    localization::{Text, language},
    model::{Action, Page},
    preferences::{DownloadDirectorySettings, ReceiveConnectivitySettings},
};
use gpui::{Context, Focusable, PromptButton, PromptLevel, Window};
use std::path::Path;
use windshare_host::{
    Model, ReceiveBrowseInput, ReceiveDownloadInput, ReceiveOpenInput, ReceiveSelection,
    ReceiveSessionState, ReceiveTransferKind,
};
use windshare_ui::Icon;

impl Desktop {
    pub fn open_native_receive_link(&self, window: &mut Window, cx: &mut Context<Self>) {
        let url = self.link_input.read(cx).value().trim().to_owned();
        let key_value = self.receive_ui.key_input.read(cx).value().trim().to_owned();
        let separate_key = (!key_value.is_empty()).then_some(key_value);
        let connectivity = cx.global::<ReceiveConnectivitySettings>().choice.to_host();
        let Runtime::Native(session) = &self.runtime else {
            return;
        };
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

    pub fn reset_native_receive(&mut self, window: &mut Window, cx: &mut Context<Self>) {
        if let Runtime::Native(session) = &self.runtime {
            let host = session.host.clone();
            host.update(cx, |store, cx| {
                store.receive_close_session(cx);
            });
        }
        self.receive_ui.sync_session(None);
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
        let prev_state = previous.receive_session.as_ref().map(|s| s.state);
        let curr_session = current.receive_session.as_ref();
        self.receive_ui
            .sync_session(curr_session.map(|s| s.session_id.as_str()));

        // Focus the separate decryption key field automatically when the host asks for it.
        if self.page == Page::Receive
            && curr_session.is_some_and(|s| s.state == ReceiveSessionState::NeedsKey)
            && prev_state != Some(ReceiveSessionState::NeedsKey)
        {
            let key_focus = self.receive_ui.key_input.read(cx).focus_handle(cx);
            window.focus(&key_focus, cx);
        }
    }

    pub(super) fn browse_native_directory(
        &self,
        session_id: String,
        directory_id: String,
        name: String,
        cx: &mut Context<Self>,
    ) {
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
        &self,
        session_id: String,
        breadcrumb_index: usize,
        cx: &mut Context<Self>,
    ) {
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
        &self,
        session_id: String,
        page_index: u32,
        force_refresh: bool,
        cx: &mut Context<Self>,
    ) {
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
        if let (Some(path), Some(op_id)) = (single_path, op_id) {
            self.receive_ui.record_entry_transfer(path, op_id, revision);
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
        if let Some(op_id) = op_id {
            self.receive_ui
                .record_entry_transfer(canonical_path, op_id, revision);
        }
    }

    pub(super) fn resume_retained_from_stage(
        &mut self,
        operation_id: &str,
        inline: bool,
        cx: &mut Context<Self>,
    ) {
        self.resume_native_receive(operation_id, cx);
        if inline {
            self.receive_ui.inline_transfer_op = Some(operation_id.to_owned());
        } else {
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

    pub fn resume_native_receive(&self, operation_id: &str, cx: &mut Context<Self>) {
        if let Runtime::Native(session) = &self.runtime {
            let host = session.host.clone();
            host.update(cx, |store, cx| store.receive_resume(operation_id, cx));
        }
    }

    pub fn redownload_native_receive(&self, operation_id: &str, cx: &mut Context<Self>) {
        if let Runtime::Native(session) = &self.runtime {
            let host = session.host.clone();
            host.update(cx, |store, cx| store.receive_redownload(operation_id, cx));
        }
    }

    pub fn confirm_discard_native_receive(
        &self,
        operation_id: &str,
        has_saved_data: bool,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        if !has_saved_data {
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

    pub fn discard_native_receive(&self, operation_id: &str, cx: &mut Context<Self>) {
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
