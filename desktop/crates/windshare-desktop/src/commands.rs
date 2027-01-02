use crate::localization::{LanguageSettings, Text};
use crate::{
    desktop::Desktop,
    feedback::{ErrorScope, ToastAction},
    flow_state::{
        COPY_FEEDBACK_MS, CopyFeedback, CopyTarget, LinkFeedback, RECEIVE_OPEN_MS, RECEIVE_SAVE_MS,
        ReceiveFlow, SampleBundle, ShareFlow,
    },
    model::{Action, Overlay, Page, ShareState, TransferState},
    sharing::{LinkDisclosure, LinkKind, SharePublication},
};
use gpui::{BorrowAppContext, ClipboardItem, Context, Focusable, Window};
use std::time::Duration;
use windshare_host::{StopKind, StopOutcome};
use windshare_ui::Icon;

const DEMO_LINK: &str = "https://windshare.example/s/kyoto-weekend";

impl Desktop {
    pub(crate) fn handle_supershare_event(
        &mut self,
        event: &crate::supershare::SuperShareEvent,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        match event {
            crate::supershare::SuperShareEvent::StartSharing => {
                self.navigate(Page::Share, window, cx);
            }
            crate::supershare::SuperShareEvent::FocusChanged => {
                // Desktop owns window focus so background completions never steal focus
                // from another workspace page or an active modal overlay.
                if self.page == Page::SuperShare && self.overlays.is_empty() {
                    self.focus_task(window, cx);
                } else {
                    tracing::debug!(
                        event = "desktop.supershare_focus_ignored",
                        session = std::process::id(),
                        page = ?self.page,
                        overlay_depth = self.overlays.len(),
                    );
                }
            }
        }
        cx.notify();
    }

    fn paste_into_input(
        &mut self,
        input: &gpui::Entity<windshare_ui::Input>,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        let pasted = cx
            .read_from_clipboard()
            .and_then(|item| item.text())
            .map(|text| text.trim().to_owned())
            .filter(|text| !text.is_empty());
        if let Some(text) = pasted {
            self.clear_error_for(ErrorScope::ClipboardPaste, "clipboard_pasted", cx);
            input.update(cx, |field, cx| field.set_value(text, cx));
        } else {
            self.report_error(
                ErrorScope::ClipboardPaste,
                "paste_clipboard",
                Text::ClipboardEmpty,
                cx,
            );
        }
        let focus = input.read(cx).focus_handle(cx);
        window.focus(&focus, cx);
    }

    pub fn dispatch(&mut self, action: Action, window: &mut Window, cx: &mut Context<Self>) {
        tracing::info!(operation = "desktop.action", session = std::process::id(), action = ?action, preview = self.runtime.is_preview());
        let idle_choices = self.idle_choices_for.take();
        match action {
            Action::ToggleIdleChoices(id) => {
                self.idle_choices_for = (idle_choices != Some(id)).then_some(id);
            }
            Action::ExtendIdle(id, hours) => self.extend_idle(id, hours, cx),
            Action::Navigate(page) => self.navigate(page, window, cx),
            Action::NewShare => {
                self.share_reveal_wakeup = None;
                if matches!(self.share_flow, ShareFlow::Running(_)) {
                    self.choose_return_sequence += 1;
                }
                self.share_flow = ShareFlow::Choose;
                self.feedback.focus_share(None);
                self.clear_error_for(ErrorScope::Share, "new_share_started", cx);
                self.navigate(Page::Share, window, cx);
            }
            Action::Receive => self.navigate(Page::Receive, window, cx),
            Action::SelectFiles => {
                if self.runtime.is_preview() {
                    self.prepare_preview_share(SampleBundle::Design, window, cx);
                } else {
                    self.choose_native(false, window, cx);
                }
            }
            Action::SelectFolder => {
                if self.runtime.is_preview() {
                    self.prepare_preview_share(SampleBundle::Photos, window, cx);
                } else {
                    self.choose_native(true, window, cx);
                }
            }
            Action::DemoLink => {
                self.link_input
                    .update(cx, |input, cx| input.set_value(DEMO_LINK, cx));
                self.open_preview(window, cx);
            }
            Action::OpenPreview => {
                if self.runtime.is_preview() {
                    self.open_preview(window, cx);
                } else {
                    self.open_native_receive(window, cx);
                }
            }
            Action::SwitchPickupEntry => self.switch_pickup_entry(window, cx),
            Action::RetryReceiveSession => self.retry_native_receive(cx),
            Action::PasteLink => {
                let input = self.link_input.clone();
                self.paste_into_input(&input, window, cx);
            }
            Action::PasteKey => {
                let input = self.receive_ui.key_input.clone();
                self.paste_into_input(&input, window, cx);
            }
            Action::SavePreview => self.save_preview(window, cx),
            Action::ResetReceive => {
                if self.runtime.is_preview() {
                    self.receive_flow = ReceiveFlow::default();
                    self.link_input
                        .update(cx, |input, cx| input.set_value("", cx));
                    self.focus_task(window, cx);
                } else {
                    self.reset_native_receive(window, cx);
                }
            }
            Action::Filter(filter) => self.filter = filter,
            Action::TransferFilter(filter) => self.transfer_filter = filter,
            Action::ViewDownloadResults => {
                self.transfer_filter = crate::transfers::TransferFilter::All;
                self.navigate(Page::Transfers, window, cx);
            }
            Action::ClearCompletedTransfers => self.clear_completed_native_receives(cx),
            Action::ToggleGrid => self.grid = !self.grid,
            Action::Detail(id) => self.open_overlay(Overlay::Detail(id), window, cx),
            Action::About => self.open_overlay(Overlay::About, window, cx),
            Action::Close => self.close_overlay(window, cx),
            Action::CopyLink(id, kind) => self.copy_link(id, kind, cx),
            Action::ToggleLink(id) => self.toggle_link(id),
            Action::SetBrowserTrace(enabled) => self.set_browser_trace(enabled),
            Action::SetSenderTrace(enabled) => self.set_sender_trace(enabled, cx),
            Action::OpenLogs => self.open_logs(cx),
            Action::EnlargeQr(id) => self.enlarge_qr(id, window, cx),
            Action::StopShare(id) => self.stop_share(id, window, cx),
            Action::ShareAgain(id) => self.share_again(id, window, cx),
            Action::ConfigureShare(id) => self.configure_share(id, window, cx),
            Action::OpenAccount(entry) => self.open_account(entry, window, cx),
            Action::ReloadAccountSelection => self.retry_account_selection(cx),
            Action::DismissCommunityNotice => {
                if self.community_notice.dismiss() {
                    tracing::info!(
                        event = "desktop.community_notice_dismissed",
                        session = std::process::id(),
                    );
                }
            }
            Action::ChooseShareRelays(id) => self.open_sharing_setup(Some(id), window, cx),
            Action::SettingsSection(section) => self.select_settings_section(section, window, cx),
            Action::ResumeShare(id) => self.resume_native_share(id, cx),
            Action::UseSavedSettings(id) => self.use_saved_settings(id, cx),
            Action::ToggleTransfer(index) => self.toggle_preview_transfer(index),
            Action::SetAutomaticChecks(choice) => self.updates.set_automatic(choice, cx),
            Action::SetNotifications(choice) => {
                crate::preferences::select_notifications(choice, cx);
            }
            Action::TogglePreviewTransferDetails => {
                self.preview_transfer_details = !self.preview_transfer_details;
            }
            Action::SetAppearance(choice) => crate::preferences::select_appearance(choice, cx),
            Action::SetShareAnimation(choice) => {
                crate::preferences::select_share_animation(choice, cx);
            }
            Action::SetLanguage(choice) => {
                cx.update_global::<LanguageSettings, _>(|settings, _| settings.select(choice));
            }
            Action::ChooseSaveDirectory => self.choose_save_directory(window, cx),
            Action::ResetSaveDirectory => {
                crate::preferences::reset_download_directory(cx);
                self.on_download_directory_changed("download_directory_reset", cx);
            }
            Action::RetrySaveDirectory => {
                crate::preferences::retry_download_directory_save(cx);
            }
            Action::OpenDownloadDirectory => self.open_download_directory(cx),
            Action::SetReceiveConnectivity(choice) => {
                crate::preferences::select_receive_connectivity(choice, cx);
            }
            Action::Toast(message) => self.notify(message, cx),
        }
        cx.notify();
    }

    fn toggle_preview_transfer(&mut self, index: usize) {
        if let Some(transfer) = self.transfers.get_mut(index) {
            transfer.state = match transfer.state {
                TransferState::Running => TransferState::Paused,
                TransferState::Paused => TransferState::Running,
                TransferState::Complete => TransferState::Complete,
            };
        }
    }

    fn request_stop_share(&mut self, id: usize, cx: &mut Context<Self>) -> StopOutcome {
        let Some(share) = self.shares.iter().find(|share| share.id == id) else {
            return StopOutcome::AlreadyEnded;
        };
        if share.finished() {
            return StopOutcome::AlreadyEnded;
        }
        if self.runtime.is_preview() {
            let kind = if share.live() {
                StopKind::Stop
            } else {
                StopKind::Cancel
            };
            if let Some(share) = self.shares.iter_mut().find(|share| share.id == id) {
                share.state = match kind {
                    StopKind::Stop => ShareState::Stopped {
                        error: None,
                        reason: windshare_host::StopReason::ShareStopped,
                    },
                    StopKind::Cancel => ShareState::Cancelled { error: None },
                };
            }
            return StopOutcome::Queued(kind);
        }
        let outcome = self.stop_native_share(id, cx);
        if let StopOutcome::Queued(kind) = outcome
            && let Some(share) = self.shares.iter_mut().find(|share| share.id == id)
        {
            share.state = ShareState::Stopping {
                cancelled: kind.is_cancel(),
            };
        }
        outcome
    }

    fn stop_share(&mut self, id: usize, window: &mut Window, cx: &mut Context<Self>) {
        let StopOutcome::Queued(kind) = self.request_stop_share(id, cx) else {
            return;
        };
        let returned_to_choose = matches!(
            self.share_flow,
            ShareFlow::Running(run) if run.share_id == id
        );
        if returned_to_choose {
            self.share_reveal_wakeup = None;
            self.share_flow = ShareFlow::Choose;
            self.choose_return_sequence += 1;
        }
        let mut closed_overlays = 0usize;
        while matches!(
            self.overlays.last().map(|frame| &frame.content),
            Some(Overlay::Detail(share_id) | Overlay::ShareQr(share_id)) if *share_id == id
        ) {
            self.close_overlay(window, cx);
            closed_overlays += 1;
        }
        if returned_to_choose && self.page == Page::Share && self.overlays.is_empty() {
            self.focus_task(window, cx);
        }
        tracing::info!(
            event = "share.stop_requested",
            session = std::process::id(),
            share_id = id,
            ?kind,
            returned_to_choose,
            closed_overlays,
            preview = self.runtime.is_preview(),
        );
        if self.runtime.is_preview() {
            self.notify_share_stopped(id, kind, cx);
        }
    }

    pub(crate) fn notify_share_stopped(
        &mut self,
        id: usize,
        kind: StopKind,
        cx: &mut Context<Self>,
    ) {
        match kind {
            StopKind::Stop => self.notify_with_action(
                Text::SharingStoppedToast,
                Some(ToastAction::Dispatch(
                    Text::ShareAgain,
                    Icon::Refresh,
                    Action::ShareAgain(id),
                )),
                cx,
            ),
            StopKind::Cancel => self.notify(Text::ShareCancelledToast, cx),
        }
    }

    fn share_again(&mut self, id: usize, window: &mut Window, cx: &mut Context<Self>) {
        self.clear_toast();
        if self.runtime.is_preview() {
            if let Some(share) = self.shares.iter_mut().find(|share| share.id == id) {
                share.state = ShareState::Live {
                    publication: SharePublication::preview(id),
                    relay_status: None,
                    idle: Some(crate::sharing::PREVIEW_IDLE),
                };
                let run = self.share_run(id, cx);
                self.link_disclosure = LinkDisclosure::Summary;
                self.navigate(Page::Share, window, cx);
                self.present_share(run, window, cx);
            }
        } else {
            self.repeat_native_share(id, window, cx);
        }
    }

    fn copy_link(&mut self, id: usize, kind: LinkKind, cx: &mut Context<Self>) {
        let Some(share) = self.shares.iter().find(|share| share.id == id) else {
            return;
        };
        let Some(publication) = share.live_publication() else {
            return;
        };
        let browser_trace = self.browser_trace;
        let Some(url) = publication.url(kind, browser_trace) else {
            return;
        };
        let traced = match kind {
            LinkKind::Primary => publication.is_traced(browser_trace),
            LinkKind::Backup => publication.is_backup_traced(browser_trace),
        };
        cx.write_to_clipboard(ClipboardItem::new_string(url.to_string()));
        let revision = self.next_operation();
        self.copy_feedback = CopyFeedback::Copied {
            target: CopyTarget::ShareLink { share_id: id, kind },
            revision,
        };
        let overlay = self.overlays.last().map(|frame| &frame.content);
        let on_link_panel = match overlay {
            Some(Overlay::Detail(share_id)) => *share_id == id,
            None => {
                self.page == Page::Share
                    && matches!(self.share_flow, ShareFlow::Running(run) if run.share_id == id)
            }
            _ => false,
        };
        let inline_feedback = match kind {
            LinkKind::Primary => on_link_panel || (overlay.is_none() && self.page == Page::Shares),
            LinkKind::Backup => on_link_panel && self.link_disclosure.expanded(id),
        };
        // Surfaces with a visible copy button acknowledge the action in place.
        if !inline_feedback {
            self.notify(
                match (kind, traced) {
                    (LinkKind::Primary, false) => Text::LinkCopied,
                    (LinkKind::Primary, true) => Text::DiagnosticLinkCopied,
                    (LinkKind::Backup, false) => Text::BackupLinkCopied,
                    (LinkKind::Backup, true) => Text::DiagnosticBackupLinkCopied,
                },
                cx,
            );
        }
        tracing::info!(
            event = "share.link_copied",
            session = std::process::id(),
            operation = revision,
            share_id = id,
            link_kind = ?kind,
            browser_trace = traced,
            inline_feedback
        );
        Self::schedule_copy_feedback_reset(revision, cx);
    }

    pub(crate) fn schedule_copy_feedback_reset(revision: usize, cx: &Context<Self>) {
        cx.spawn(async move |view, cx| {
            cx.background_executor()
                .timer(Duration::from_millis(COPY_FEEDBACK_MS))
                .await;
            let _ = view.update(cx, |this, cx| {
                if matches!(this.copy_feedback, CopyFeedback::Copied { revision: current, .. } if current == revision) {
                    this.copy_feedback = CopyFeedback::Idle;
                    cx.notify();
                }
            });
        })
        .detach();
    }

    pub const fn next_operation(&mut self) -> usize {
        self.operation_sequence += 1;
        self.operation_sequence
    }

    fn open_preview(&mut self, window: &mut Window, cx: &mut Context<Self>) {
        if !matches!(self.receive_flow, ReceiveFlow::Link { .. }) {
            return;
        }
        let link = self.link_input.read(cx).value();
        if link.is_empty() {
            return;
        }
        if !link.starts_with("https://") || !link.contains("/s/") {
            self.receive_flow = ReceiveFlow::Link {
                feedback: LinkFeedback::Invalid,
            };
            self.focus_task(window, cx);
            return;
        }
        let operation = self.next_operation();
        self.receive_flow = ReceiveFlow::Opening { operation };
        self.on_receive_link_entry_exit(cx);
        self.focus_task(window, cx);
        tracing::info!(
            event = "receive.opening",
            operation,
            session = std::process::id(),
            preview = true
        );
        cx.spawn(async move |view, cx| {
            cx.background_executor().timer(Duration::from_millis(RECEIVE_OPEN_MS)).await;
            let _ = view.update(cx, |this, cx| {
                if matches!(this.receive_flow, ReceiveFlow::Opening { operation: current } if current == operation) {
                    this.receive_flow = ReceiveFlow::Files;
                    tracing::info!(event = "receive.files_ready", operation, preview = true);
                    cx.notify();
                }
            });
        }).detach();
    }

    fn save_preview(&mut self, window: &mut Window, cx: &mut Context<Self>) {
        if !matches!(self.receive_flow, ReceiveFlow::Files) {
            return;
        }
        let operation = self.next_operation();
        self.receive_flow = ReceiveFlow::Saving { operation };
        self.focus_task(window, cx);
        tracing::info!(
            event = "receive.saving",
            operation,
            session = std::process::id(),
            preview = true
        );
        cx.spawn(async move |view, cx| {
            cx.background_executor().timer(Duration::from_millis(RECEIVE_SAVE_MS)).await;
            let _ = view.update(cx, |this, cx| {
                if matches!(this.receive_flow, ReceiveFlow::Saving { operation: current } if current == operation) {
                    this.receive_flow = ReceiveFlow::Saved;
                    tracing::info!(event = "receive.saved_preview", operation, writes_to_disk = false);
                    cx.notify();
                }
            });
        }).detach();
    }
}
