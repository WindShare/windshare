use super::{ErrorAlert, ErrorMessage, ErrorScope, ShellFeedback};
use windshare_host::{ActionEvent, ActionEvents, Failure, HostAction, Model, RefreshSource};

fn selection_failure(action: &HostAction, error: &Failure) -> bool {
    matches!(action, HostAction::Download { .. })
        && matches!(
            error.code.as_str(),
            Failure::CODE_RECEIVE_SELECTION_TOO_LARGE | "invalid_selection"
        )
}

fn receive_session(action: &HostAction) -> Option<&str> {
    match action {
        HostAction::Download { session_id, .. }
        | HostAction::Browse(session_id)
        | HostAction::DismissPageError(session_id) => Some(session_id),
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
        HostAction::CloseSession => receive_session(previous).is_some(),
        // Following the suggested fix often changes the selection or the recovery command.
        HostAction::Download { session_id, .. } => {
            selection_failure(previous, error) && receive_session(previous) == Some(session_id)
        }
        HostAction::Discard(id) | HostAction::DismissTransfer(id) | HostAction::Redownload(id) => {
            transfer_id(previous) == Some(id)
        }
        HostAction::Stop(id) | HostAction::Cancel(id) => matches!(
            previous,
            HostAction::ResumeShare(other) | HostAction::SwitchRelay(other) |
            HostAction::UseSavedSettings(other) | HostAction::Stop(other) | HostAction::Cancel(other)
                if other == id
        ),
        _ => false,
    }
}

impl ShellFeedback {
    pub fn visible_host_failure(&self) -> Option<&Failure> {
        let ErrorMessage::Host(failures) = &self.error()?.message else {
            return None;
        };
        failures.last().map(|(_, failure)| failure.as_ref())
    }

    pub(super) const fn renew_alert_id(&mut self) {
        if let Some(alert) = &mut self.error {
            self.next_sequence += 1;
            alert.id = self.next_sequence;
        }
    }

    fn retire_host_failures(&mut self, resolved: impl Fn(&HostAction, &Failure) -> bool) {
        let Some(ErrorAlert {
            message: ErrorMessage::Host(active),
            ..
        }) = &mut self.error
        else {
            return;
        };
        let old_len = active.len();
        active.retain(|(action, error)| !resolved(action, error));
        if active.is_empty() {
            self.error = None;
        } else if active.len() != old_len {
            // A queued close click must not dismiss the newly revealed alert.
            self.renew_alert_id();
        }
    }

    pub fn selection_edited(&mut self) {
        self.retire_host_failures(selection_failure);
    }

    pub fn reset_receive_session(&mut self) {
        self.retire_host_failures(|action, _| receive_session(action).is_some());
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
        if current.action_events.sequence() != previous.action_events.sequence() {
            self.apply_host_events(current.action_events.since(&previous.action_events));
        }
        let session = current
            .receive_session
            .as_ref()
            .map(|s| s.session_id.as_str());
        self.retire_host_failures(|action, _| {
            // A reply for a closed explorer may share a wakeup with its replacement.
            receive_session(action).is_some_and(|id| Some(id) != session)
                || transfer_id(action).is_some_and(|id| {
                    !current.receives.iter().any(|tr| tr.operation_id == id)
                        && previous.receives.iter().any(|tr| tr.operation_id == id)
                })
        });
    }

    /// Folding each event into the active alert makes the result independent of GUI batching.
    pub(super) fn apply_host_events<'a>(&mut self, events: impl Iterator<Item = &'a ActionEvent>) {
        for event in events {
            let action = &event.action;
            let Err(error) = &event.result else {
                self.retire_host_failures(|old, failure| resolves(action, old, failure));
                continue;
            };
            let mut failures = match self.error.take() {
                Some(ErrorAlert {
                    message: ErrorMessage::Host(active),
                    ..
                }) => active,
                _ => Vec::new(),
            };
            let replaces_selection = selection_failure(action, error);
            failures.retain(|(old, failure)| {
                let same_selection_form = replaces_selection
                    && selection_failure(old, failure)
                    && receive_session(action) == receive_session(old);
                !(same_selection_form || action.same_workflow(old))
            });
            if failures.len() == ActionEvents::CAPACITY {
                failures.remove(0);
            }
            failures.push((action.clone(), error.clone()));
            let id = self.show_error(ErrorScope::Host, ErrorMessage::Host(failures));
            tracing::debug!(
                event = "desktop.host_alert_shown",
                alert_id = id,
                sequence = event.sequence
            );
        }
    }
}
