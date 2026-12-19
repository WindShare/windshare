use crate::{
    desktop::Desktop,
    feedback::{DownloadSummary, ToastMessage},
    localization::Text,
    model::{Action, Page},
};
use gpui::{Context, Window};
use windshare_host::{DownloadNotice, Model, ReceiveChange, ReceiveTransfer, ReceiveTransitions};
use windshare_ui::Icon;

#[cfg(test)]
#[path = "receive_feedback_tests.rs"]
mod tests;

#[derive(Debug, Default, PartialEq, Eq)]
enum DownloadFeedback<'a> {
    #[default]
    None,
    Single(DownloadNotice<'a>),
    Summary(DownloadSummary),
}

impl<'a> DownloadFeedback<'a> {
    // The host sorts rows by urgency. A later row must not hide an earlier failure.
    // Only a lone completion has an unambiguous folder to reveal.
    fn include(&mut self, notice: DownloadNotice<'a>) {
        match self {
            Self::None | Self::Single(DownloadNotice::Started) => *self = Self::Single(notice),
            _ if notice == DownloadNotice::Started => {}
            Self::Single(first) => {
                let mut summary = DownloadSummary::default();
                summary.include(*first);
                summary.include(notice);
                *self = Self::Summary(summary);
            }
            Self::Summary(summary) => summary.include(notice),
        }
    }
}

impl DownloadSummary {
    const fn include(&mut self, notice: DownloadNotice<'_>) {
        match notice {
            DownloadNotice::Started => {}
            DownloadNotice::Completed(_) => self.completed += 1,
            DownloadNotice::Partial => self.partial += 1,
            DownloadNotice::Failed => self.failed += 1,
        }
    }
}

impl Desktop {
    pub(super) fn notify_receive_transitions(
        &mut self,
        transitions: &mut ReceiveTransitions,
        previous: &Model,
        current: &Model,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        let mut feedback = DownloadFeedback::default();
        transitions.observe(previous, current, |transfer, change| match change {
            ReceiveChange::DiscardPrompt(prompt) => {
                self.prompt_refused_discard(transfer, prompt, window, cx);
            }
            ReceiveChange::Download(notice) => {
                if self.should_notify_transfer(current, transfer, notice) {
                    feedback.include(notice);
                }
            }
        });
        let message = match feedback {
            DownloadFeedback::None => return,
            DownloadFeedback::Single(DownloadNotice::Completed(target)) => {
                self.last_completed_receive_path = Some(target.to_owned());
                self.notify_with_action(
                    Text::DownloadCompletedToast,
                    Some((Text::OpenFolder, Icon::Folder, Action::RevealLastReceived)),
                    cx,
                );
                return;
            }
            DownloadFeedback::Single(DownloadNotice::Started) => Text::DownloadStartedToast.into(),
            DownloadFeedback::Single(DownloadNotice::Partial) => Text::DownloadPartialToast.into(),
            DownloadFeedback::Single(DownloadNotice::Failed) => Text::DownloadFailedToast.into(),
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
        notice: DownloadNotice<'_>,
    ) -> bool {
        if self.page == Page::Transfers {
            return false;
        }
        if notice == DownloadNotice::Started {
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
