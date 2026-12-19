use crate::{
    desktop::Desktop,
    feedback::{DownloadSummary, ToastAction, ToastMessage},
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
    fn toast(self) -> Option<(ToastMessage, ToastAction)> {
        let view = |action| ToastAction::Dispatch(Text::ViewTransfers, Icon::Activity, action);
        let message = match self {
            Self::None => return None,
            Self::Single(DownloadNotice::Completed(target)) => {
                return Some((
                    Text::DownloadCompletedToast.into(),
                    ToastAction::RevealReceived(target.into()),
                ));
            }
            Self::Single(DownloadNotice::Started) => {
                return Some((
                    Text::DownloadStartedToast.into(),
                    view(Action::Navigate(Page::Transfers)),
                ));
            }
            Self::Single(DownloadNotice::Partial) => Text::DownloadPartialToast.into(),
            Self::Single(DownloadNotice::Failed) => Text::DownloadFailedToast.into(),
            Self::Summary(summary) => ToastMessage::DownloadSummary(summary),
        };
        Some((message, view(Action::ViewDownloadResults)))
    }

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

/// Visibility decides whether to send the whole batch. Filtering individual tasks
/// first could turn a mixed outcome into a misleading single success.
#[derive(Default)]
struct DownloadBatch<'a> {
    results: Vec<&'a ReceiveTransfer>,
    feedback: DownloadFeedback<'a>,
}

impl<'a> DownloadBatch<'a> {
    fn include(&mut self, transfer: &'a ReceiveTransfer, notice: DownloadNotice<'a>) {
        if notice != DownloadNotice::Started {
            self.results.push(transfer);
        }
        self.feedback.include(notice);
    }

    fn notification(self, shown: impl FnOnce(&[&ReceiveTransfer]) -> bool) -> DownloadFeedback<'a> {
        if !self.results.is_empty() && shown(&self.results) {
            DownloadFeedback::None
        } else {
            self.feedback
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
        let mut batch = DownloadBatch::default();
        transitions.observe(previous, current, |transfer, change| match change {
            ReceiveChange::DiscardPrompt(prompt) => {
                self.prompt_refused_discard(transfer, prompt, window, cx);
            }
            ReceiveChange::Download(DownloadNotice::Started)
                if matches!(self.page, Page::Transfers | Page::Receive)
                    || self.receive_ui.inline_transfer_op.as_ref()
                        == Some(&transfer.operation_id) => {}
            ReceiveChange::Download(notice) => batch.include(transfer, notice),
        });
        let feedback = batch.notification(|results| {
            let shown = self.overlays.is_empty()
                && match self.page {
                    Page::Transfers => self
                        .transfer_filter
                        .shows_results(&current.receives, results),
                    Page::Receive => self.receive_shows_results(current, results, cx),
                    _ => false,
                };
            tracing::debug!(
                event = "desktop.download_results_visibility",
                session_id = ?current.session_id,
                revision = current.revision,
                page = ?self.page,
                overlay_depth = self.overlays.len(),
                results = results.len(),
                shown,
            );
            shown
        });
        let Some((message, action)) = feedback.toast() else {
            return;
        };
        if let ToastMessage::DownloadSummary(summary) = message {
            tracing::debug!(
                event = "desktop.download_results_grouped",
                session_id = ?current.session_id,
                revision = current.revision,
                completed = summary.completed,
                partial = summary.partial,
                failed = summary.failed,
            );
        }
        self.notify_with_action(message, Some(action), cx);
    }
}
