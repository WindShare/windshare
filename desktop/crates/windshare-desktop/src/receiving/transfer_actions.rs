use crate::{
    desktop::Desktop,
    feedback::ErrorScope,
    live::Runtime,
    localization::{Text, language},
    model::{Action, Page},
    preferences::{DownloadDirectoryError, DownloadDirectorySettings, ReceiveConnectivitySettings},
};
use gpui::{Context, PromptButton, PromptLevel, Window};
use std::path::Path;
use windshare_host::{ReceiveDownloadInput, ReceiveSelection, ReceiveTransferKind};
use windshare_ui::Icon;

#[derive(Clone, Copy)]
enum RedownloadAfterConfirm {
    Standard,
    ExplorerEntry,
    InlinePreview,
}

#[derive(Clone, Copy)]
struct RedownloadConfirmContext {
    restart_reusable_bytes: u64,
    completed_bytes: u64,
    published_files: u64,
    has_checkpoint_conflict: bool,
}

impl Desktop {
    pub(super) fn download_explorer_selection(
        &mut self,
        session_id: String,
        scope_path: Option<String>,
        scope_name: Option<String>,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        let (selection, display_name, display_kind) = match self.receive_ui.build_selection() {
            Some(built) => (built.selection, built.display_name, built.display_kind),
            None => match scope_path {
                Some(path) => (
                    ReceiveSelection::Paths(vec![path]),
                    scope_name,
                    Some(ReceiveTransferKind::Directory),
                ),
                None => (ReceiveSelection::All, scope_name, None),
            },
        };
        if self
            .start_native_receive_download(
                session_id,
                selection,
                display_name,
                display_kind,
                false,
                window,
                cx,
            )
            .is_some()
        {
            self.receive_ui.clear_selection();
        }
    }

    pub(super) fn start_entry_quick_download(
        &mut self,
        session_id: String,
        canonical_path: String,
        display_name: String,
        kind: ReceiveTransferKind,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        if self.is_native_entry_downloading(&canonical_path, cx) {
            return;
        }
        let _ = self.start_native_receive_download(
            session_id,
            ReceiveSelection::Paths(vec![canonical_path]),
            Some(display_name),
            Some(kind),
            false,
            window,
            cx,
        );
    }

    pub(super) fn resume_entry_transfer(&mut self, operation_id: &str, cx: &mut Context<Self>) {
        self.receive_ui.undismiss_dock_transfer(operation_id);
        self.resume_native_receive(operation_id, cx);
        cx.notify();
    }

    pub(super) fn redownload_entry_transfer(
        &mut self,
        operation_id: &str,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        self.confirm_redownload_with_action(
            operation_id,
            RedownloadAfterConfirm::ExplorerEntry,
            window,
            cx,
        );
    }

    pub(super) fn confirm_redownload_inline_preview(
        &mut self,
        operation_id: &str,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        self.confirm_redownload_with_action(
            operation_id,
            RedownloadAfterConfirm::InlinePreview,
            window,
            cx,
        );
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

    #[allow(clippy::too_many_arguments)]
    pub(super) fn start_native_receive_download(
        &mut self,
        session_id: String,
        selection: ReceiveSelection,
        display_name: Option<String>,
        display_kind: Option<ReceiveTransferKind>,
        inline: bool,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) -> Option<String> {
        let Runtime::Native(session) = &self.runtime else {
            return None;
        };
        let host = session.host.clone();
        let destination = match cx.global::<DownloadDirectorySettings>().destination_path() {
            Ok(destination) => {
                self.clear_error_for(
                    ErrorScope::DownloadDirectory,
                    "download_directory_resolved",
                    cx,
                );
                destination
            }
            Err(error) => {
                tracing::warn!(
                    event = "desktop.receive_download_rejected",
                    session = std::process::id(),
                    session_id = %session_id,
                    %error,
                );
                self.report_download_directory_error(error, cx);
                return None;
            }
        };
        let connectivity = cx.global::<ReceiveConnectivitySettings>().choice.to_host();
        // Yield any in-flight loading preview so the user's explicit download gets
        // full P2P/relay priority without fetching the file twice; already-decoded
        // previews stay visible and any loading lightbox closes cleanly.
        self.yield_loading_receive_preview_for_download(window, cx);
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

    pub fn confirm_redownload_native_receive(
        &mut self,
        operation_id: &str,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        self.confirm_redownload_with_action(
            operation_id,
            RedownloadAfterConfirm::Standard,
            window,
            cx,
        );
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

    fn redownload_confirm_context(
        &self,
        operation_id: &str,
        cx: &Context<Self>,
    ) -> Option<RedownloadConfirmContext> {
        let Runtime::Native(session) = &self.runtime else {
            return None;
        };
        session
            .model(cx)
            .receives
            .iter()
            .find(|transfer| transfer.operation_id == operation_id)
            .filter(|transfer| transfer.should_confirm_redownload())
            .map(|transfer| RedownloadConfirmContext {
                restart_reusable_bytes: transfer.restart_reusable_bytes,
                completed_bytes: transfer.completed_bytes,
                published_files: transfer.published_files,
                has_checkpoint_conflict: transfer.has_checkpoint_conflict(),
            })
    }

    fn execute_redownload_native_receive(
        &mut self,
        operation_id: &str,
        after: RedownloadAfterConfirm,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        match after {
            RedownloadAfterConfirm::Standard => self.redownload_native_receive(operation_id, cx),
            RedownloadAfterConfirm::ExplorerEntry => {
                self.receive_ui.undismiss_dock_transfer(operation_id);
                self.redownload_native_receive(operation_id, cx);
                cx.notify();
            }
            RedownloadAfterConfirm::InlinePreview => {
                self.receive_ui.inline_transfer_op = Some(operation_id.to_owned());
                self.redownload_native_receive(operation_id, cx);
                self.close_receive_preview_overlay_if_open(window, cx);
            }
        }
    }

    fn confirm_redownload_with_action(
        &mut self,
        operation_id: &str,
        after: RedownloadAfterConfirm,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        let Some(confirm) = self.redownload_confirm_context(operation_id, cx) else {
            self.execute_redownload_native_receive(operation_id, after, window, cx);
            return;
        };
        tracing::info!(
            event = "desktop.receive_redownload_confirm_prompted",
            operation_id = %operation_id,
            restart_reusable_bytes = confirm.restart_reusable_bytes,
            completed_bytes = confirm.completed_bytes,
            published_files = confirm.published_files,
            has_checkpoint_conflict = confirm.has_checkpoint_conflict,
        );
        let op_id = operation_id.to_owned();
        Self::confirm_receive_warning(
            Text::RedownloadConfirmTitle,
            Text::RedownloadConfirmDetail,
            Text::RedownloadConfirmAction,
            window,
            cx,
            move |this, window, cx| {
                this.execute_redownload_native_receive(&op_id, after, window, cx);
            },
        );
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
        let op_id = operation_id.to_owned();
        Self::confirm_receive_warning(
            Text::DiscardConfirmTitle,
            Text::DiscardConfirmDetail,
            Text::DiscardConfirmAction,
            window,
            cx,
            move |this, _, cx| this.discard_native_receive(&op_id, cx),
        );
    }

    fn confirm_receive_warning(
        title: Text,
        detail: Text,
        action: Text,
        window: &mut Window,
        cx: &mut Context<Self>,
        on_confirm: impl FnOnce(&mut Self, &mut Window, &mut Context<Self>) + 'static,
    ) {
        let locale = language(cx);
        let answer = window.prompt(
            PromptLevel::Warning,
            locale.text(title),
            Some(locale.text(detail)),
            &[
                PromptButton::Cancel(locale.text(Text::Cancel).into()),
                PromptButton::Other(locale.text(action).into()),
            ],
            cx,
        );
        cx.spawn_in(window, async move |view, cx| {
            if answer.await == Ok(1) {
                let _ = view.update_in(cx, on_confirm);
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

    pub(crate) fn report_download_directory_error(
        &mut self,
        error: DownloadDirectoryError,
        cx: &mut Context<Self>,
    ) {
        let message = match error {
            DownloadDirectoryError::NonUtf8Path => Text::DownloadFolderInvalidEncoding,
            DownloadDirectoryError::EmptyPath => Text::DownloadFolderInvalidPath,
        };
        self.report_error(
            ErrorScope::DownloadDirectory,
            "download_directory",
            message,
            cx,
        );
    }

    pub(crate) fn on_download_directory_changed(
        &mut self,
        reason: &'static str,
        cx: &mut Context<Self>,
    ) {
        // Previous transfers keep their original destinations when the default changes.
        self.clear_error_for(ErrorScope::DownloadDirectory, reason, cx);
        self.clear_error_for(ErrorScope::OpenDownloadDirectory, reason, cx);
        self.refresh_retained_receives(cx);
    }

    pub(crate) fn open_download_directory(&mut self, cx: &mut Context<Self>) {
        let path = cx.global::<DownloadDirectorySettings>().effective_path();
        self.reveal_path(&path, ErrorScope::OpenDownloadDirectory, cx);
    }

    pub fn reveal_received_path(&mut self, target: &str, cx: &mut Context<Self>) {
        self.reveal_path(Path::new(target), ErrorScope::RevealReceivedOutput, cx);
    }

    fn reveal_path(&mut self, path: &Path, scope: ErrorScope, cx: &mut Context<Self>) {
        if path.is_file() {
            cx.reveal_path(path);
        } else if path.is_dir() {
            cx.open_with_system(path);
        } else if let Some(parent) = path.parent().filter(|dir| dir.is_dir()) {
            cx.open_with_system(parent);
        } else {
            self.report_error(scope, "saved_folder", Text::SavedFolderUnavailable, cx);
            return;
        }
        self.clear_error_for(scope, "saved_folder_opened", cx);
    }
}
