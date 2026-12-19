mod recovery;

use self::recovery::{Recovery, TransferRecovery};
use super::{ErrorAlert, ShellFeedback};
use crate::{localization::Language, model::Page};
use std::cell::Cell;
use windshare_host::{
    ActionEvent, ActionEvents, DownloadOrigin, Failure, HostAction, Model, ShareState,
};

#[cfg(test)]
#[path = "host_tests.rs"]
mod tests;

/// The UI can show one reason at a time. Each affected operation still owns
/// its own recovery, even when a single dismissal covers several failures.
pub(super) struct HostFailure {
    id: usize,
    action: HostAction,
    recovery: Option<TransferRecovery>,
    error: Box<Failure>,
    presented: Cell<bool>,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum CommandNotice<'a> {
    Operation,
    TransferDownload(&'a str),
    Download,
    CheckedDownload,
    PreviousDownload,
}

#[derive(Default)]
pub(super) enum ReceiveFocus {
    #[default]
    Idle,
    Browsing(String),
    Closing(String),
}

impl ReceiveFocus {
    fn session(&self) -> Option<&str> {
        match self {
            Self::Browsing(id) => Some(id),
            Self::Idle | Self::Closing(_) => None,
        }
    }
}

impl HostFailure {
    fn notice_scope(&self) -> (Option<&str>, CommandNotice<'_>) {
        if let Some(session) = self.action.download_session() {
            let notice = if checked_selection(&self.action).is_some() {
                CommandNotice::CheckedDownload
            } else {
                CommandNotice::Download
            };
            return (Some(session), notice);
        }
        match &self.action {
            HostAction::ResumeDownload(launch) | HostAction::Redownload(launch) => {
                (None, CommandNotice::TransferDownload(&launch.transfer_id))
            }
            _ => (None, CommandNotice::Operation),
        }
    }

    fn notice(&self, session: Option<&str>) -> CommandNotice<'_> {
        let (owner, notice) = self.notice_scope();
        if owner.is_some() && owner != session {
            CommandNotice::PreviousDownload
        } else {
            notice
        }
    }

    // An oversized command never leaves the client, so its editable selection
    // still exists. A host rejection (including invalid_selection) belongs to
    // an already submitted download, even if the user has since selected more.
    fn editable_selection(&self) -> Option<(&str, u64)> {
        if self.error.code == Failure::CODE_RECEIVE_SELECTION_TOO_LARGE {
            checked_selection(&self.action)
        } else {
            None
        }
    }

    fn matches_request(&self, action: &HostAction) -> bool {
        self.action.same_workflow(action)
            && self
                .editable_selection()
                .is_none_or(|selection| checked_selection(action) == Some(selection))
    }

    fn superseded_by(&self, action: &HostAction, next: Option<&TransferRecovery>) -> bool {
        self.matches_request(action)
            && self
                .recovery
                .as_ref()
                .is_none_or(|owner| next.is_some_and(|other| owner.same_problem(other)))
    }

    fn resolved_by_reply(&self, action: &HostAction) -> bool {
        // An acknowledgement can join a running task, queue a restart after
        // pause, or only begin cleanup. A bound failure needs snapshot evidence.
        self.recovery.is_none()
            && (self.matches_request(action) || retires_related_action(action, &self.action))
    }

    fn retire_on_snapshot(&mut self, previous: &Model, current: &Model) -> bool {
        if let Some(recovery) = &mut self.recovery {
            return match recovery.observe(current) {
                Recovery::Unchanged => false,
                Recovery::ExternalOwnerReleased => {
                    let presented = self.presented.get();
                    tracing::debug!(
                        event = "desktop.external_download_owner_released",
                        alert_id = self.id,
                        revision = current.revision,
                        presented,
                    );
                    presented
                }
                Recovery::Resolved => true,
            };
        }
        let action = &self.action;
        if let Some(id) = share_recovery(action) {
            // Account authorization or an external configuration change can
            // publish the share without repeating the rejected command.
            return current
                .operations
                .iter()
                .find(|op| op.id == id)
                .is_some_and(|op| {
                    op.is_ended()
                        || op
                            .share()
                            .is_some_and(|share| matches!(share.state, ShareState::Sharing { .. }))
                });
        }
        action.transfer_id().is_some_and(|id| {
            !current.receives.iter().any(|tr| tr.operation_id == id)
                && previous.receives.iter().any(|tr| tr.operation_id == id)
        })
    }

    fn was_presented_for_previous_session(&self, session: Option<&str>) -> bool {
        self.presented.get() && self.notice(session) == CommandNotice::PreviousDownload
    }

    fn was_presented_after_release(&self) -> bool {
        self.presented.get()
            && self
                .recovery
                .as_ref()
                .is_some_and(TransferRecovery::external_owner_released)
    }

    fn same_notice(&self, other: &Self) -> bool {
        self.error == other.error && self.notice_scope() == other.notice_scope()
    }
}

#[derive(Clone, Copy)]
pub(super) enum VisibleAlert<'a> {
    Local(&'a ErrorAlert),
    Command(&'a HostFailure, CommandNotice<'a>, usize),
}

impl VisibleAlert<'_> {
    pub(super) const fn id(self) -> usize {
        match self {
            Self::Local(alert) => alert.id,
            Self::Command(entry, ..) => entry.id,
        }
    }

    pub(super) fn message(self, locale: Language, model: Option<&Model>) -> String {
        match self {
            Self::Local(alert) => locale.error_message(&alert.message),
            Self::Command(entry, notice, count) => {
                let name = match notice {
                    CommandNotice::TransferDownload(id) => model
                        .and_then(|model| model.receives.iter().find(|row| row.operation_id == id))
                        .map(|row| row.name.as_str())
                        .filter(|name| !name.is_empty()),
                    _ => None,
                };
                locale.command_failure(notice, &entry.error, count, name)
            }
        }
    }
}

fn checked_selection(action: &HostAction) -> Option<(&str, u64)> {
    match action {
        HostAction::Download {
            session_id,
            origin: DownloadOrigin::Checked { revision },
            ..
        } => Some((session_id, *revision)),
        _ => None,
    }
}

fn browsing_session(action: &HostAction) -> Option<&str> {
    match action {
        HostAction::Browse(session) | HostAction::DismissPageError(session) => Some(session),
        _ => None,
    }
}

fn share_recovery(action: &HostAction) -> Option<&str> {
    match action {
        HostAction::ResumeShare(id)
        | HostAction::SwitchRelay(id)
        | HostAction::UseSavedSettings(id) => Some(id),
        _ => None,
    }
}

fn retires_related_action(success: &HostAction, previous: &HostAction) -> bool {
    match success {
        HostAction::Discard(_) | HostAction::DismissTransfer(_) | HostAction::Redownload(_) => {
            previous.transfer_id() == success.transfer_id()
        }
        HostAction::Stop(id) | HostAction::Cancel(id) => {
            share_recovery(previous) == Some(id)
                || matches!(previous, HostAction::Stop(other) | HostAction::Cancel(other) if other == id)
        }
        _ => false,
    }
}

impl ShellFeedback {
    pub(super) fn visible_error(&self) -> Option<VisibleAlert<'_>> {
        let local = self.local_error.as_ref();
        if let Some(latest) = self.host_failures.last()
            && local.is_none_or(|alert| alert.id < latest.id)
        {
            let count = self
                .host_failures
                .iter()
                .filter(|e| e.same_notice(latest))
                .count();
            let notice = latest.notice(self.receive_focus.session());
            return Some(VisibleAlert::Command(latest, notice, count));
        }
        local.map(VisibleAlert::Local)
    }

    // Only the banner delivers an alert. Deduplication, keyboard handling and a
    // newer error covering this one must not consume an unseen rejection.
    pub(super) fn present_error(&self) -> Option<VisibleAlert<'_>> {
        let alert = self.visible_error()?;
        if let VisibleAlert::Command(latest, notice, count) = alert
            && !latest.presented.get()
        {
            for entry in &self.host_failures {
                if entry.same_notice(latest) {
                    entry.presented.set(true);
                }
            }
            tracing::debug!(
                event = "desktop.command_failure_presented",
                alert_id = latest.id,
                session_id = latest.notice_scope().0,
                ?notice,
                count,
            );
        }
        Some(alert)
    }

    pub fn visible_host_failure(&self) -> Option<&Failure> {
        match self.visible_error()? {
            VisibleAlert::Command(entry, ..) => Some(&entry.error),
            VisibleAlert::Local(_) => None,
        }
    }

    pub fn dismiss_active_error(&mut self) -> Option<usize> {
        let active = self.visible_error()?;
        let id = active.id();
        match active {
            VisibleAlert::Local(_) => self.local_error = None,
            VisibleAlert::Command(..) => {
                let latest = self.host_failures.pop()?;
                self.host_failures
                    .retain(|entry| !entry.same_notice(&latest));
            }
        }
        Some(id)
    }

    pub fn sync_selection(&mut self, (session, revision): (&str, u64)) {
        self.host_failures.retain(|entry| {
            entry
                .editable_selection()
                .is_none_or(|(owner, rejected)| owner != session || rejected == revision)
        });
    }

    pub(super) fn leave_page(&mut self, to: Page) {
        let session = self.receive_focus.session();
        self.host_failures
            .retain(|entry| match entry.notice(session) {
                _ if entry.was_presented_after_release() => false,
                CommandNotice::Operation => false,
                CommandNotice::PreviousDownload | CommandNotice::TransferDownload(_) => {
                    !entry.presented.get()
                }
                CommandNotice::Download | CommandNotice::CheckedDownload => {
                    !entry.presented.get()
                        || matches!(to, Page::Receive | Page::Transfers)
                        || (to == Page::Settings && entry.error.code == "invalid_destination")
                }
            });
    }

    pub(super) fn begin_alert(&mut self) -> usize {
        // A late rejection only explains a past action. Once shown, it must
        // not reappear when the user dismisses a newer alert.
        let session = self.receive_focus.session();
        self.host_failures.retain(|entry| {
            !entry.was_presented_for_previous_session(session)
                && !entry.was_presented_after_release()
        });
        self.next_sequence += 1;
        self.next_sequence
    }

    fn receive_focus_changed(&mut self) {
        let session = self.receive_focus.session();
        self.host_failures.retain(|entry| {
            !entry.was_presented_for_previous_session(session)
                && browsing_session(&entry.action).is_none_or(|id| Some(id) == session)
        });
    }

    fn observe_receive_session(&mut self, current: &Model) {
        // Progress snapshots can still refer to the session the user just closed.
        // Its close acknowledgement must not count as another departure.
        let next = match (&self.receive_focus, &current.receive_session) {
            (ReceiveFocus::Idle, None) => return,
            (ReceiveFocus::Browsing(id) | ReceiveFocus::Closing(id), Some(s))
                if *id == s.session_id =>
            {
                return;
            }
            (_, Some(s)) => ReceiveFocus::Browsing(s.session_id.clone()),
            (_, None) => ReceiveFocus::Idle,
        };
        let changed = self.receive_focus.session() != next.session();
        self.receive_focus = next;
        if changed {
            self.receive_focus_changed();
        }
    }

    pub fn reset_receive_session(&mut self) {
        if let ReceiveFocus::Browsing(id) = &mut self.receive_focus {
            self.receive_focus = ReceiveFocus::Closing(std::mem::take(id));
            self.receive_focus_changed();
        }
    }

    pub fn focus_share(&mut self, operation: Option<&str>) {
        self.host_failures
            .retain(|entry| share_recovery(&entry.action).is_none_or(|id| Some(id) == operation));
    }

    pub fn download_directory_changed(&mut self) {
        self.refreshes.reset_retained();
        let session = self.receive_focus.session();
        self.host_failures.retain(|entry| {
            // Restarts keep the existing task's destination, even when the
            // default directory for newly created downloads changes.
            !matches!(entry.action, HostAction::Download { .. })
                || entry.error.code != "invalid_destination"
                || (entry.notice(session) == CommandNotice::PreviousDownload
                    && !entry.presented.get())
        });
    }

    pub fn reconcile_host(&mut self, previous: &Model, current: &Model) {
        self.refreshes.reconcile(current);
        self.observe_receive_session(current);
        self.apply_host_events(current.action_events.since(&previous.action_events));
        self.host_failures
            .retain_mut(|entry| !entry.retire_on_snapshot(previous, current));
    }

    pub(super) fn apply_host_events<'a>(&mut self, events: impl Iterator<Item = &'a ActionEvent>) {
        for event in events {
            let action = &event.action;
            let Err(rejection) = &event.result else {
                let session = self.receive_focus.session();
                let current_download = session.is_some() && action.download_session() == session;
                self.host_failures.retain(|entry| {
                    !(entry.resolved_by_reply(action)
                        || current_download && entry.was_presented_for_previous_session(session))
                });
                continue;
            };
            if browsing_session(action).is_some_and(|id| Some(id) != self.receive_focus.session()) {
                continue;
            }
            let error = &rejection.failure;
            let recovery = TransferRecovery::for_rejection(action, rejection);
            self.host_failures
                .retain(|entry| !entry.superseded_by(action, recovery.as_ref()));
            let id = self.begin_alert();
            if self.host_failures.len() == ActionEvents::CAPACITY {
                self.host_failures.remove(0);
            }
            self.host_failures.push(HostFailure {
                id,
                action: action.clone(),
                recovery,
                error: error.clone(),
                presented: Cell::new(false),
            });
            tracing::debug!(
                event = "desktop.command_failure_recorded",
                alert_id = id,
                sequence = event.sequence,
                code = %error.code,
            );
        }
    }
}
