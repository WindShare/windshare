use super::{ErrorAlert, ShellFeedback};
use crate::{localization::Language, model::Page};
use windshare_host::{
    ActionEvent, ActionEvents, Failure, HostAction, Model, RefreshSource, ShareState,
};

#[cfg(test)]
#[path = "host_tests.rs"]
mod tests;

/// The UI can show one reason at a time. Each affected operation still owns
/// its own recovery, even when a single dismissal covers several failures.
pub(super) struct HostFailure {
    id: usize,
    action: HostAction,
    error: Box<Failure>,
}

impl HostFailure {
    fn same_notice(&self, other: &Self) -> bool {
        self.error == other.error
            && matches!(self.action, HostAction::Download { .. })
                == matches!(other.action, HostAction::Download { .. })
    }
}

#[derive(Clone, Copy)]
pub(super) enum VisibleAlert<'a> {
    Local(&'a ErrorAlert),
    Command(&'a HostFailure, usize),
}

impl VisibleAlert<'_> {
    pub(super) const fn id(self) -> usize {
        match self {
            Self::Local(alert) => alert.id,
            Self::Command(entry, _) => entry.id,
        }
    }

    pub(super) fn message(self, locale: Language) -> String {
        match self {
            Self::Local(alert) => locale.error_message(&alert.message),
            Self::Command(entry, count) => {
                locale.command_failure(&entry.action, &entry.error, count)
            }
        }
    }
}

fn invalid_selection_session<'a>(action: &'a HostAction, error: &Failure) -> Option<&'a str> {
    match action {
        HostAction::Download { session_id, .. }
            if matches!(
                error.code.as_str(),
                Failure::CODE_RECEIVE_SELECTION_TOO_LARGE | "invalid_selection"
            ) =>
        {
            Some(session_id)
        }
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

fn resolves(success: &HostAction, previous: &HostAction, error: &Failure) -> bool {
    if success.same_workflow(previous) {
        return true;
    }
    match success {
        // Closing a browser leaves its requested downloads running. A rejected
        // launch has no transfer row that could explain the missing download.
        HostAction::CloseSession => browsing_session(previous).is_some(),
        HostAction::Download { session_id, .. } => {
            invalid_selection_session(previous, error) == Some(session_id)
        }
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
            return Some(VisibleAlert::Command(latest, count));
        }
        local.map(VisibleAlert::Local)
    }

    pub fn visible_host_failure(&self) -> Option<&Failure> {
        match self.visible_error()? {
            VisibleAlert::Command(entry, _) => Some(&entry.error),
            VisibleAlert::Local(_) => None,
        }
    }

    pub fn dismiss_active_error(&mut self) -> Option<usize> {
        let active = self.visible_error()?;
        let id = active.id();
        match active {
            VisibleAlert::Local(_) => self.local_error = None,
            VisibleAlert::Command(_, _) => {
                let latest = self.host_failures.pop()?;
                self.host_failures
                    .retain(|entry| !entry.same_notice(&latest));
            }
        }
        Some(id)
    }

    fn retire_host_failures(&mut self, resolved: impl Fn(&HostAction, &Failure) -> bool) {
        self.host_failures
            .retain(|entry| !resolved(&entry.action, &entry.error));
    }

    pub fn selection_edited(&mut self, session: &str) {
        self.retire_host_failures(|action, error| {
            invalid_selection_session(action, error) == Some(session)
        });
    }

    pub(super) fn leave_page(&mut self, to: Page) {
        self.host_failures.retain(|entry| {
            matches!(entry.action, HostAction::Download { .. })
                && (matches!(to, Page::Receive | Page::Transfers)
                    || (to == Page::Settings && entry.error.code == "invalid_destination"))
        });
    }

    pub fn reset_receive_session(&mut self) {
        self.retire_host_failures(|action, _| browsing_session(action).is_some());
    }

    pub fn focus_share(&mut self, operation: Option<&str>) {
        self.retire_host_failures(|action, _| {
            share_recovery(action).is_some_and(|id| Some(id) != operation)
        });
    }

    pub fn download_directory_changed(&mut self) {
        self.muted_refreshes.clear();
        self.retire_host_failures(|action, error| {
            matches!(action, HostAction::Download { .. }) && error.code == "invalid_destination"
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
        self.apply_host_events(current.action_events.since(&previous.action_events));
        let session = current
            .receive_session
            .as_ref()
            .map(|s| s.session_id.as_str());
        self.retire_host_failures(|action, _| {
            if let Some(id) = share_recovery(action) {
                // Account authorization or an external configuration change can
                // publish the share without repeating the rejected command.
                return current
                    .operations
                    .iter()
                    .find(|op| op.id == id)
                    .is_some_and(|op| {
                        op.is_ended()
                            || op.share().is_some_and(|share| {
                                matches!(share.state, ShareState::Sharing { .. })
                            })
                    });
            }
            browsing_session(action).is_some_and(|id| Some(id) != session)
                || transfer_id(action).is_some_and(|id| {
                    !current.receives.iter().any(|tr| tr.operation_id == id)
                        && previous.receives.iter().any(|tr| tr.operation_id == id)
                })
        });
    }

    pub(super) fn apply_host_events<'a>(&mut self, events: impl Iterator<Item = &'a ActionEvent>) {
        for event in events {
            let action = &event.action;
            let Err(error) = &event.result else {
                self.retire_host_failures(|old, failure| resolves(action, old, failure));
                continue;
            };
            if let Some(session_id) = invalid_selection_session(action, error) {
                self.selection_edited(session_id);
            }
            self.retire_host_failures(|old, _| action.same_workflow(old));
            if self.host_failures.len() == ActionEvents::CAPACITY {
                self.host_failures.remove(0);
            }
            self.next_sequence += 1;
            self.host_failures.push(HostFailure {
                id: self.next_sequence,
                action: action.clone(),
                error: error.clone(),
            });
            tracing::debug!(
                event = "desktop.command_failure_recorded",
                alert_id = self.next_sequence,
                sequence = event.sequence,
                code = %error.code,
            );
        }
    }
}
