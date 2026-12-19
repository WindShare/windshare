mod recovery;

use self::recovery::TransferRecovery;
use super::{ErrorAlert, ShellFeedback};
use crate::{localization::Language, model::Page};
use std::cell::Cell;
use windshare_host::{
    ActionEvent, ActionEvents, DownloadOrigin, Failure, HostAction, Model, RefreshSource,
    ShareState,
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
pub enum CommandNotice {
    Operation,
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
    fn notice_scope(&self) -> (Option<&str>, CommandNotice) {
        let HostAction::Download {
            session_id, origin, ..
        } = &self.action
        else {
            return (None, CommandNotice::Operation);
        };
        let notice = match origin {
            DownloadOrigin::Direct => CommandNotice::Download,
            DownloadOrigin::Checked { .. } => CommandNotice::CheckedDownload,
        };
        (Some(session_id), notice)
    }

    fn notice(&self, session: Option<&str>) -> CommandNotice {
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

    fn resolved_by_snapshot(&self, previous: &Model, current: &Model) -> bool {
        if let Some(recovery) = &self.recovery {
            return recovery.resolved(current);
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
        transfer_id(action).is_some_and(|id| {
            !current.receives.iter().any(|tr| tr.operation_id == id)
                && previous.receives.iter().any(|tr| tr.operation_id == id)
        })
    }

    fn same_notice(&self, other: &Self) -> bool {
        self.error == other.error && self.notice_scope() == other.notice_scope()
    }
}

#[derive(Clone, Copy)]
pub(super) enum VisibleAlert<'a> {
    Local(&'a ErrorAlert),
    Command(&'a HostFailure, CommandNotice, usize),
}

impl VisibleAlert<'_> {
    pub(super) const fn id(self) -> usize {
        match self {
            Self::Local(alert) => alert.id,
            Self::Command(entry, ..) => entry.id,
        }
    }

    pub(super) fn message(self, locale: Language) -> String {
        match self {
            Self::Local(alert) => locale.error_message(&alert.message),
            Self::Command(entry, notice, count) => {
                locale.command_failure(notice, &entry.error, count)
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

fn transfer_id(action: &HostAction) -> Option<&str> {
    match action {
        HostAction::Pause(id)
        | HostAction::ResumeDownload(id)
        | HostAction::Redownload(id)
        | HostAction::Discard(id)
        | HostAction::DismissTransfer(id) => Some(id),
        _ => None,
    }
}

fn retires_related_action(success: &HostAction, previous: &HostAction) -> bool {
    match success {
        HostAction::Discard(id) | HostAction::DismissTransfer(id) | HostAction::Redownload(id) => {
            transfer_id(previous) == Some(id)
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
                CommandNotice::Operation => false,
                CommandNotice::PreviousDownload => !entry.presented.get(),
                CommandNotice::Download | CommandNotice::CheckedDownload => {
                    !entry.presented.get()
                        || matches!(to, Page::Receive | Page::Transfers)
                        || (to == Page::Settings && entry.error.code == "invalid_destination")
                }
            });
    }

    // A rejected launch may have no transfer row. Keep it until delivered,
    // but never resurrect a previous share's banner after it is superseded.
    fn retire_presented_previous_downloads(&mut self) {
        let session = self.receive_focus.session();
        self.host_failures.retain(|entry| {
            !entry.presented.get() || entry.notice(session) != CommandNotice::PreviousDownload
        });
    }

    pub(super) fn begin_alert(&mut self) -> usize {
        self.retire_presented_previous_downloads();
        self.next_sequence += 1;
        self.next_sequence
    }

    fn receive_focus_changed(&mut self) {
        self.retire_presented_previous_downloads();
        let session = self.receive_focus.session();
        self.host_failures
            .retain(|entry| browsing_session(&entry.action).is_none_or(|id| Some(id) == session));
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
        self.muted_refreshes.clear();
        let session = self.receive_focus.session();
        self.host_failures.retain(|entry| {
            entry.error.code != "invalid_destination"
                || match entry.notice(session) {
                    CommandNotice::Operation => true,
                    CommandNotice::Download | CommandNotice::CheckedDownload => false,
                    // Repairing the directory cannot restart an unreported, rejected request.
                    CommandNotice::PreviousDownload => !entry.presented.get(),
                }
        });
    }

    pub fn mute_refresh(&mut self, source: RefreshSource) {
        self.muted_refreshes.insert(source);
    }

    pub fn refresh_muted(&self, source: RefreshSource) -> bool {
        self.muted_refreshes.contains(&source)
    }

    pub fn reconcile_host(&mut self, previous: &Model, current: &Model) {
        self.muted_refreshes.retain(|source| {
            current.refresh_failures.contains_key(source)
                && previous.refresh_failures.get(source) == current.refresh_failures.get(source)
        });
        self.observe_receive_session(current);
        self.apply_host_events(current.action_events.since(&previous.action_events));
        self.host_failures
            .retain(|entry| !entry.resolved_by_snapshot(previous, current));
    }

    pub(super) fn apply_host_events<'a>(&mut self, events: impl Iterator<Item = &'a ActionEvent>) {
        for event in events {
            let action = &event.action;
            let Err(rejection) = &event.result else {
                if let HostAction::Download { session_id, .. } = action
                    && Some(session_id.as_str()) == self.receive_focus.session()
                {
                    self.retire_presented_previous_downloads();
                }
                self.host_failures
                    .retain(|entry| !entry.resolved_by_reply(action));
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
