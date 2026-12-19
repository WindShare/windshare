use super::selection::BuiltSelection;
use crate::{
    desktop::Desktop,
    feedback::ErrorScope,
    live::Runtime,
    localization::{Text, language},
    preferences::{DownloadDirectoryError, DownloadDirectorySettings, ReceiveConnectivitySettings},
};
use gpui::{App, Context, PromptButton, PromptLevel, Window};
use std::path::Path;
use windshare_host::{
    DiscardIntent, DiscardPrompt, DownloadOrigin, ReceiveDownloadInput, ReceiveSelection,
    ReceiveTransfer, ReceiveTransferKind, TransferLaunch,
};

enum DiscardAction {
    Clear(String),
    Redownload(TransferLaunch, RedownloadPresentation),
}

impl DiscardAction {
    fn transfer_id(&self) -> &str {
        match self {
            Self::Clear(id) => id,
            Self::Redownload(launch, _) => &launch.transfer_id,
        }
    }
}

enum RedownloadPresentation {
    Standard,
    ExplorerEntry,
    InlinePreview,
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
        let (selection, origin) = self.receive_ui.checked_download().unwrap_or_else(|| {
            let scope = BuiltSelection {
                display_kind: scope_path.as_ref().map(|_| ReceiveTransferKind::Directory),
                selection: scope_path.map_or(ReceiveSelection::All, |path| {
                    ReceiveSelection::Paths(vec![path])
                }),
                display_name: scope_name,
            };
            (scope, DownloadOrigin::Direct)
        });
        self.start_native_receive_download(session_id, selection, origin, false, window, cx);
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
        self.start_native_receive_download(
            session_id,
            BuiltSelection::entry(canonical_path, display_name, kind),
            DownloadOrigin::Direct,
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
        self.confirm_discard_action(
            DiscardAction::Redownload(
                self.receive_ui.transfer_launch(operation_id),
                RedownloadPresentation::ExplorerEntry,
            ),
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
        self.confirm_discard_action(
            DiscardAction::Redownload(
                self.receive_ui.transfer_launch(operation_id),
                RedownloadPresentation::InlinePreview,
            ),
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

    pub(super) fn start_native_receive_download(
        &mut self,
        session_id: String,
        download: BuiltSelection,
        origin: DownloadOrigin,
        inline: bool,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        let Runtime::Native(session) = &self.runtime else {
            return;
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
                return;
            }
        };
        let connectivity = cx.global::<ReceiveConnectivitySettings>().choice.to_host();
        // Yield any in-flight loading preview so the user's explicit download gets
        // full P2P/relay priority without fetching the file twice; already-decoded
        // previews stay visible and any loading lightbox closes cleanly.
        self.yield_loading_receive_preview_for_download(window, cx);
        let BuiltSelection {
            selection,
            display_name,
            display_kind,
        } = download;
        let op_id = host.update(cx, |store, cx| {
            store.receive_download(
                ReceiveDownloadInput {
                    session_id,
                    origin,
                    destination,
                    selection,
                    display_name,
                    display_kind,
                    connectivity: Some(connectivity),
                },
                cx,
            )
        });
        if let Some(op_id) = op_id {
            if matches!(origin, DownloadOrigin::Checked { .. }) {
                self.clear_receive_selection(cx);
            }
            if inline {
                self.receive_ui.inline_transfer_op = Some(op_id);
            } else {
                self.receive_ui.undismiss_dock_transfer(&op_id);
            }
            cx.notify();
        }
    }

    pub fn pause_native_receive(&self, operation_id: &str, cx: &mut Context<Self>) {
        if let Runtime::Native(session) = &self.runtime {
            let host = session.host.clone();
            host.update(cx, |store, cx| store.receive_pause(operation_id, cx));
        }
    }

    pub(super) fn resume_native_receive(&mut self, operation_id: &str, cx: &mut Context<Self>) {
        self.resume_transfer(self.receive_ui.transfer_launch(operation_id), cx);
    }

    pub(crate) fn resume_transfer(&mut self, launch: TransferLaunch, cx: &mut Context<Self>) {
        self.receive_ui
            .clear_pending_resume_for(&launch.transfer_id);
        let connectivity = cx.global::<ReceiveConnectivitySettings>().choice.to_host();
        if let Runtime::Native(session) = &self.runtime {
            let host = session.host.clone();
            host.update(cx, |store, cx| {
                store.receive_resume(launch, Some(connectivity), cx);
            });
        }
    }

    pub(super) fn confirm_redownload_native_receive(
        &mut self,
        operation_id: &str,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        self.confirm_redownload(self.receive_ui.transfer_launch(operation_id), window, cx);
    }

    pub(crate) fn confirm_redownload(
        &mut self,
        launch: TransferLaunch,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        self.confirm_discard_action(
            DiscardAction::Redownload(launch, RedownloadPresentation::Standard),
            window,
            cx,
        );
    }

    fn redownload_native_receive(
        &self,
        launch: TransferLaunch,
        discard: DiscardIntent,
        cx: &mut Context<Self>,
    ) {
        let connectivity = cx.global::<ReceiveConnectivitySettings>().choice.to_host();
        if let Runtime::Native(session) = &self.runtime {
            let host = session.host.clone();
            host.update(cx, |store, cx| {
                store.receive_redownload(launch, discard, Some(connectivity), cx);
            });
        }
    }

    pub fn confirm_discard_native_receive(
        &mut self,
        operation_id: &str,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        self.confirm_discard_action(DiscardAction::Clear(operation_id.to_owned()), window, cx);
    }

    // A scan can finish between rendering a row and clicking it. A vanished
    // or newly active transfer must not fall through to one-click discard.
    fn discard_target<'a>(
        &self,
        action: &DiscardAction,
        cx: &'a App,
    ) -> Option<&'a ReceiveTransfer> {
        let Runtime::Native(session) = &self.runtime else {
            return None;
        };
        session
            .model(cx)
            .receives
            .iter()
            .find(|transfer| transfer.operation_id == action.transfer_id())
            .filter(|transfer| match action {
                DiscardAction::Clear(_) => transfer.can_discard,
                DiscardAction::Redownload(..) => transfer.can_redownload,
            })
    }

    fn confirm_discard_action(
        &mut self,
        action: DiscardAction,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        let Some(transfer) = self.discard_target(&action, cx) else {
            return;
        };
        if transfer.should_confirm_discard() {
            self.prompt_discard_action(action, window, cx);
        } else {
            // A link already known to be exhausted has no continuation to lose.
            // The host must never widen a conditional request based on a later state.
            let target = transfer.receive_operation_id.clone();
            let intent = if transfer.continuation.cannot_continue_on_link() {
                DiscardIntent::allow_progress_loss(target)
            } else {
                DiscardIntent::if_no_progress(target)
            };
            self.execute_discard_action(action, intent, window, cx);
        }
    }

    // A refused discard has already applied its launch origin (dock or preview).
    // Only retry the disk operation after the user accepts the prompt.
    pub(crate) fn prompt_refused_discard(
        &self,
        row: &ReceiveTransfer,
        prompt: &DiscardPrompt,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        let action = match prompt {
            DiscardPrompt::Clear { .. } => DiscardAction::Clear(row.operation_id.clone()),
            DiscardPrompt::Redownload { request_id } => {
                let Runtime::Native(session) = &self.runtime else {
                    return;
                };
                let launch = session
                    .model(cx)
                    .action_events
                    .redownload_launch(request_id, &row.operation_id);
                DiscardAction::Redownload(launch, RedownloadPresentation::Standard)
            }
        };
        if self.discard_target(&action, cx).is_some_and(|live| {
            live.receive_operation_id == row.receive_operation_id
                && live.discard_prompt.as_ref() == Some(prompt)
        }) {
            self.prompt_discard_action(action, window, cx);
        }
    }

    fn prompt_discard_action(
        &self,
        action: DiscardAction,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        let Some(transfer) = self.discard_target(&action, cx) else {
            return;
        };
        let (event, title, detail, button) = match action {
            DiscardAction::Clear(_) => (
                "desktop.receive_discard_confirm_prompted",
                Text::DiscardConfirmTitle,
                Text::DiscardConfirmDetail,
                Text::DiscardConfirmAction,
            ),
            DiscardAction::Redownload(..) => (
                "desktop.receive_redownload_confirm_prompted",
                Text::RedownloadConfirmTitle,
                Text::RedownloadConfirmDetail,
                Text::RedownloadConfirmAction,
            ),
        };
        let checkpoint_id = transfer.receive_operation_id.clone();
        tracing::info!(
            event,
            operation_id = %action.transfer_id(),
            receive_operation_id = %checkpoint_id,
            checkpoint_progress = ?transfer.checkpoint_progress,
            restart_reusable_bytes = transfer.restart_reusable_bytes,
            unverified_bytes = transfer.unverified_bytes,
            completed_bytes = transfer.completed_bytes,
            pending_resume_bytes = transfer.pending_resume_bytes,
            published_files = transfer.published_files,
            has_checkpoint_conflict = transfer.has_checkpoint_conflict(),
        );
        let locale = language(cx);
        let answer = window.prompt(
            PromptLevel::Warning,
            locale.text(title),
            Some(locale.text(detail)),
            &[
                PromptButton::Cancel(locale.text(Text::Cancel).into()),
                PromptButton::Other(locale.text(button).into()),
            ],
            cx,
        );
        cx.spawn_in(window, async move |view, cx| {
            if answer.await != Ok(1) {
                return;
            }
            let _ = view.update_in(cx, |this, window, cx| {
                // Redownload reuses the row ID for a different disk operation.
                if this
                    .discard_target(&action, cx)
                    .is_some_and(|current| current.receive_operation_id == checkpoint_id)
                {
                    this.execute_discard_action(
                        action,
                        DiscardIntent::allow_progress_loss(checkpoint_id),
                        window,
                        cx,
                    );
                }
            });
        })
        .detach();
    }

    fn execute_discard_action(
        &mut self,
        action: DiscardAction,
        discard: DiscardIntent,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        match action {
            DiscardAction::Clear(id) => self.discard_native_receive(&id, discard, cx),
            DiscardAction::Redownload(launch, presentation) => {
                // A delayed confirmation may still restart the task, but it cannot
                // take over another session's preview or transfer dock.
                if self.receive_ui.owns_launch(&launch) {
                    match presentation {
                        RedownloadPresentation::Standard => {}
                        RedownloadPresentation::ExplorerEntry => {
                            self.receive_ui.undismiss_dock_transfer(&launch.transfer_id);
                            cx.notify();
                        }
                        RedownloadPresentation::InlinePreview => {
                            self.receive_ui.inline_transfer_op = Some(launch.transfer_id.clone());
                            self.close_receive_preview_overlay_if_open(window, cx);
                        }
                    }
                }
                self.redownload_native_receive(launch, discard, cx);
            }
        }
    }

    fn discard_native_receive(
        &mut self,
        operation_id: &str,
        discard: DiscardIntent,
        cx: &mut Context<Self>,
    ) {
        self.receive_ui.clear_pending_resume_for(operation_id);
        if let Runtime::Native(session) = &self.runtime {
            let host = session.host.clone();
            host.update(cx, |store, cx| {
                store.receive_discard(operation_id, discard, cx)
            });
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
        self.feedback.download_directory_changed();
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
