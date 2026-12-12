use super::Runtime;
use crate::{
    desktop::Desktop,
    localization::{Text, language},
    model::{Action, Overlay, Page, SettingsSection, ShareSource},
};
use gpui::{App, Context};
use windshare_host::{
    ConfigFailure, Connection, Failure, HostAction, Model, RefreshSource, StopKind,
};
use windshare_ui::Icon;

#[cfg(test)]
#[path = "command_feedback_tests.rs"]
mod tests;

impl Desktop {
    pub(super) fn apply_command_feedback(
        &mut self,
        previous: &Model,
        current: &Model,
        cx: &mut Context<Self>,
    ) {
        // A successful setup may have repaired the file. Only a fresh read
        // can confirm recovery, even if the preferences themselves did not change.
        if current
            .refresh_failures
            .contains_key(&RefreshSource::Preferences)
            && current.setup != previous.setup
            && matches!(current.setup, windshare_host::Setup::Finished { .. })
            && let Runtime::Native(session) = &self.runtime
        {
            session.controller(cx).refresh_preferences();
        }
        if current.action_events.sequence() == previous.action_events.sequence() {
            return;
        }
        let events = || current.action_events.since(&previous.action_events);
        self.feedback.apply_host_events(events());
        for event in events().filter(|event| event.result.is_ok()) {
            match &event.action {
                HostAction::Stop(operation_id) | HostAction::Cancel(operation_id) => {
                    let Some(share) = self.shares.iter().find(|share| {
                        matches!(&share.source, ShareSource::Native { operation_id: id } if id == operation_id)
                    }) else { continue; };
                    let kind = if matches!(event.action, HostAction::Stop(_)) {
                        StopKind::Stop
                    } else {
                        StopKind::Cancel
                    };
                    self.notify_share_stopped(share.id, kind, cx);
                }
                HostAction::Download { operation_id, .. }
                    if self.page != Page::Receive
                        && self.receive_ui.inline_transfer_op.as_ref() != Some(operation_id)
                        && current.receives.iter().any(|transfer| {
                            transfer.operation_id == *operation_id && transfer.is_active()
                        }) =>
                {
                    self.notify_with_action(
                        Text::DownloadStartedToast,
                        Some((
                            Text::ViewTransfers,
                            Icon::Activity,
                            Action::Navigate(Page::Transfers),
                        )),
                        cx,
                    );
                }
                _ => {}
            }
        }
    }

    pub(crate) fn runtime_notices(
        &self,
        rendered_config: Option<&ConfigFailure>,
        cx: &App,
    ) -> Vec<String> {
        let Runtime::Native(session) = &self.runtime else {
            return Vec::new();
        };
        let model = session.model(cx);
        let locale = language(cx);
        if model.refresh_failures.is_empty()
            && !matches!(model.connection, Connection::Closed(Err(_)))
        {
            return Vec::new();
        }
        let dialog = self.overlays.last().and_then(|frame| match &frame.content {
            Overlay::SharingSetup(_, dialog) => Some(dialog.read(cx)),
            _ => None,
        });
        let inline = if dialog.is_none()
            && self.page == Page::Settings
            && self.settings_section == SettingsSection::Network
        {
            self.network_ui.inline_feedback(model).and_then(Result::err)
        } else {
            None
        };
        let shown = dialog
            .and_then(|dialog| dialog.visible_failure(cx))
            .or(inline.as_deref());
        select_runtime_notices(
            model,
            self.page,
            self.settings_section,
            rendered_config,
            &[shown, self.feedback.visible_host_failure()],
        )
        .into_iter()
        .map(|notice| match notice {
            RuntimeNotice::Closed(error) => error.to_owned(),
            RuntimeNotice::Refresh(error) => locale.failure_message(error),
        })
        .collect()
    }
}

#[derive(Debug, PartialEq, Eq)]
enum RuntimeNotice<'a> {
    Closed(&'a str),
    Refresh(&'a Failure),
}

fn same_failure(left: &Failure, right: &Failure) -> bool {
    left == right || (left.config_failure.is_some() && left.config_failure == right.config_failure)
}

fn select_runtime_notices<'a>(
    model: &'a Model,
    page: Page,
    section: SettingsSection,
    rendered_config: Option<&ConfigFailure>,
    shown: &[Option<&Failure>],
) -> Vec<RuntimeNotice<'a>> {
    let mut notices = Vec::new();
    if let Connection::Closed(Err(error)) = &model.connection {
        notices.push(RuntimeNotice::Closed(error));
    }
    for (&source, failure) in &model.refresh_failures {
        let relevant = match source {
            RefreshSource::Preferences => matches!(page, Page::Share | Page::Settings),
            RefreshSource::AccountSelection | RefreshSource::AccountView => {
                page == Page::Share
                    || (page == Page::Settings && section == SettingsSection::Account)
            }
            RefreshSource::RetainedRequest | RefreshSource::RetainedScan => {
                matches!(page, Page::Receive | Page::Transfers)
            }
        };
        // A modal showing progress owns no error. Suppress only the exact
        // diagnostic rendered elsewhere, leaving its lifetime with its source.
        if !relevant
            || rendered_config.is_some_and(|c| failure.config_failure.as_deref() == Some(c))
            || shown
                .iter()
                .flatten()
                .any(|other| same_failure(other, failure))
            || notices.iter().any(|notice| {
                matches!(notice,
                RuntimeNotice::Refresh(other) if same_failure(other, failure))
            })
        {
            continue;
        }
        notices.push(RuntimeNotice::Refresh(failure));
    }
    notices
}
