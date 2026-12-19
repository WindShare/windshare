use crate::{
    desktop::Desktop,
    feedback::{DownloadSummary, ToastMessage},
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
enum TransferNotice<'a> {
    Started,
    Completed(&'a str),
    Partial,
    Failed,
}

#[derive(Debug, Default, PartialEq, Eq)]
enum DownloadFeedback<'a> {
    #[default]
    None,
    Single(TransferNotice<'a>),
    Summary(DownloadSummary),
}

impl<'a> DownloadFeedback<'a> {
    // The host sorts rows by urgency. A later row must not hide an earlier failure.
    // Only a lone completion has an unambiguous folder to reveal.
    fn include(&mut self, notice: TransferNotice<'a>) {
        match self {
            Self::None | Self::Single(TransferNotice::Started) => *self = Self::Single(notice),
            _ if notice == TransferNotice::Started => {}
            Self::Single(first) => {
                let mut summary = DownloadSummary::default();
                first.count_into(&mut summary);
                notice.count_into(&mut summary);
                *self = Self::Summary(summary);
            }
            Self::Summary(summary) => notice.count_into(summary),
        }
    }
}

impl TransferNotice<'_> {
    const fn count_into(self, summary: &mut DownloadSummary) {
        match self {
            Self::Started => {}
            Self::Completed(_) => summary.completed += 1,
            Self::Partial => summary.partial += 1,
            Self::Failed => summary.failed += 1,
        }
    }
}

fn transfer_notice<'a>(
    prior: Option<&ReceiveTransfer>,
    transfer: &'a ReceiveTransfer,
    accepted: bool,
) -> Option<TransferNotice<'a>> {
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
        ReceiveTransferState::Completed => {
            Some(TransferNotice::Completed(transfer.reveal_target()))
        }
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
        let mut feedback = DownloadFeedback::default();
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
            if self.should_notify_transfer(current, transfer, notice) {
                feedback.include(notice);
            }
        }
        let message = match feedback {
            DownloadFeedback::None => return,
            DownloadFeedback::Single(TransferNotice::Completed(target)) => {
                self.last_completed_receive_path = Some(target.to_owned());
                self.notify_with_action(
                    Text::DownloadCompletedToast,
                    Some((Text::OpenFolder, Icon::Folder, Action::RevealLastReceived)),
                    cx,
                );
                return;
            }
            DownloadFeedback::Single(TransferNotice::Started) => Text::DownloadStartedToast.into(),
            DownloadFeedback::Single(TransferNotice::Partial) => Text::DownloadPartialToast.into(),
            DownloadFeedback::Single(TransferNotice::Failed) => Text::DownloadFailedToast.into(),
            DownloadFeedback::Summary(summary) => {
                tracing::debug!(
                    event = "desktop.download_results_grouped",
                    session_id = ?current.session_id,
                    revision = current.revision,
                    completed = summary.completed,
                    partial = summary.partial,
                    failed = summary.failed,
                );
                ToastMessage::DownloadSummary(summary)
            }
        };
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

    fn should_notify_transfer(
        &self,
        current: &Model,
        transfer: &ReceiveTransfer,
        notice: TransferNotice<'_>,
    ) -> bool {
        if self.page == Page::Transfers {
            return false;
        }
        if notice == TransferNotice::Started {
            return self.page != Page::Receive
                && self.receive_ui.inline_transfer_op.as_ref() != Some(&transfer.operation_id);
        }
        if self.page != Page::Receive || !self.overlays.is_empty() {
            return true;
        }
        let Some(session) = &current.receive_session else {
            return true;
        };
        if session.single_file.is_some() {
            return self
                .find_inline_single_file_transfer(current, session)
                .is_none_or(|inline| inline.operation_id != transfer.operation_id);
        }
        session.share_instance.is_empty()
            || session.share_instance != transfer.share_instance
            || self
                .receive_ui
                .is_dock_transfer_dismissed(&transfer.operation_id)
    }
}
