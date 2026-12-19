use crate::{
    desktop::Desktop,
    localization::Text,
    model::{Action, Page},
};
use gpui::{Context, Window};
use std::collections::HashSet;
use windshare_host::{Model, ReceiveTransfer, ReceiveTransferState};
use windshare_ui::Icon;

#[cfg(test)]
#[path = "receive_feedback_tests.rs"]
mod tests;

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum TransferNotice {
    Started,
    Completed,
    Partial,
    Failed,
}

fn transfer_notice(
    prior: Option<&ReceiveTransfer>,
    transfer: &ReceiveTransfer,
    accepted: bool,
) -> Option<TransferNotice> {
    let was_active = prior.is_some_and(ReceiveTransfer::is_active);
    // A refused discard restores the previous terminal state while the user
    // reviews the prompt. That state is not the outcome of a new download.
    if transfer.retained || transfer.external_running || transfer.discard_prompt.is_some() {
        return None;
    }
    if transfer.is_active() {
        return (accepted && !was_active && transfer.state != ReceiveTransferState::Pausing)
            .then_some(TransferNotice::Started);
    }
    // A retry can settle between snapshots, even back into the same failure.
    // A receipt for a row we already saw never re-announces that attempt.
    let new_attempt = prior.map_or(accepted, |old| transfer.attempt > old.attempt);
    if !was_active && !new_attempt {
        return None;
    }
    match transfer.state {
        ReceiveTransferState::Completed => Some(TransferNotice::Completed),
        ReceiveTransferState::Partial => Some(TransferNotice::Partial),
        ReceiveTransferState::Failed => Some(TransferNotice::Failed),
        _ => None,
    }
}

impl Desktop {
    pub(super) fn notify_receive_transitions(
        &mut self,
        previous: &Model,
        current: &Model,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        let accepted: HashSet<_> = current
            .action_events
            .accepted_downloads_since(&previous.action_events)
            .map(|(_, transfer_id)| transfer_id)
            .collect();
        for (index, transfer) in current.receives.iter().enumerate() {
            // Progress snapshots normally keep the same order, including long histories.
            let prior = previous
                .receives
                .get(index)
                .filter(|old| old.operation_id == transfer.operation_id)
                .or_else(|| {
                    previous
                        .receives
                        .iter()
                        .find(|old| old.operation_id == transfer.operation_id)
                });
            if let Some(prompt) = &transfer.discard_prompt
                && prior.and_then(|old| old.discard_prompt.as_ref()) != Some(prompt)
            {
                self.prompt_refused_discard(transfer, prompt, window, cx);
                continue;
            }
            let Some(notice) = transfer_notice(
                prior,
                transfer,
                accepted.contains(transfer.operation_id.as_str()),
            ) else {
                continue;
            };
            if self.page == Page::Transfers {
                continue;
            }
            if notice == TransferNotice::Started {
                if self.page != Page::Receive
                    && self.receive_ui.inline_transfer_op.as_ref() != Some(&transfer.operation_id)
                {
                    self.notify_transfer_action(Text::DownloadStartedToast, cx);
                }
                continue;
            }
            let viewing_inline = self.page == Page::Receive
                && self.overlays.is_empty()
                && current.receive_session.as_ref().is_some_and(|session| {
                    session.single_file.is_some()
                        && self
                            .find_inline_single_file_transfer(current, session)
                            .is_some_and(|inline| inline.operation_id == transfer.operation_id)
                });
            let viewing_receive_dock = self.page == Page::Receive
                && self.overlays.is_empty()
                && current.receive_session.as_ref().is_some_and(|session| {
                    session.single_file.is_none()
                        && !session.share_instance.is_empty()
                        && session.share_instance == transfer.share_instance
                        && !transfer.retained
                        && !self
                            .receive_ui
                            .is_dock_transfer_dismissed(&transfer.operation_id)
                });
            if viewing_inline || viewing_receive_dock {
                continue;
            }
            match notice {
                TransferNotice::Completed => {
                    // An inline completion must not retarget an existing toast.
                    self.last_completed_receive_path = Some(transfer.reveal_target().to_owned());
                    self.notify_with_action(
                        Text::DownloadCompletedToast,
                        Some((Text::OpenFolder, Icon::Folder, Action::RevealLastReceived)),
                        cx,
                    );
                }
                TransferNotice::Partial => {
                    self.notify_transfer_action(Text::DownloadPartialToast, cx);
                }
                TransferNotice::Failed => {
                    self.notify_transfer_action(Text::DownloadFailedToast, cx);
                }
                TransferNotice::Started => {}
            }
        }
    }

    fn notify_transfer_action(&mut self, message: Text, cx: &mut Context<Self>) {
        self.notify_with_action(
            message,
            Some((
                Text::ViewTransfers,
                Icon::Activity,
                Action::Navigate(Page::Transfers),
            )),
            cx,
        );
    }
}
