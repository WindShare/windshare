use super::Runtime;
use crate::{
    desktop::Desktop,
    localization::{Text, language},
    model::{Overlay, Page, SettingsSection, ShareSource},
};
use gpui::{Context, Div, prelude::*, px};
use windshare_host::{
    ConfigFailure, Connection, Failure, HostAction, Model, RefreshSource, ShareState, StopKind,
};
use windshare_ui::{Button, ButtonStyle, Icon, Theme, Tone, row};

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
        if should_recheck_preferences(previous, current)
            && let Runtime::Native(session) = &self.runtime
        {
            tracing::debug!(event = "desktop.preferences_recheck", session_id = ?current.session_id, revision = current.revision);
            session.controller(cx).refresh_preferences();
        }
        self.feedback.reconcile_host(previous, current);
        if current.action_events.sequence() == previous.action_events.sequence() {
            return;
        }
        // Local validation can reach this observer after the user edits the selection.
        self.feedback
            .sync_selection(self.receive_ui.selection_identity());
        // A reply for the previous share may arrive after the next one opens.
        if self.page == Page::Share && self.overlays.is_empty() {
            let focused = match self.share_flow {
                crate::flow_state::ShareFlow::Running(run) => {
                    super::session::share_operation_id(&self.shares, run.share_id)
                }
                crate::flow_state::ShareFlow::Choose => None,
            };
            self.feedback.focus_share(focused);
        }
        for event in current
            .action_events
            .since(&previous.action_events)
            .filter(|event| event.result.is_ok())
        {
            let (operation_id, kind) = match &event.action {
                HostAction::Stop(id) => (id, StopKind::Stop),
                HostAction::Cancel(id) => (id, StopKind::Cancel),
                _ => continue,
            };
            if let Some(share) = self.shares.iter().find(|share| {
                matches!(&share.source, ShareSource::Native { operation_id: id } if id == operation_id)
            }) {
                self.notify_share_stopped(share.id, kind, cx);
            }
        }
    }

    pub(crate) fn runtime_notices(
        &self,
        theme: Theme,
        rendered_config: Option<&ConfigFailure>,
        cx: &Context<Self>,
    ) -> Vec<Div> {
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
        .filter_map(|notice| {
            let message = match notice {
                RuntimeNotice::Closed(error) => error.to_owned(),
                RuntimeNotice::Refresh(source, error) => {
                    if source.is_retained() {
                        if self.feedback.refresh_muted(source) {
                            return None;
                        }
                        return Some(Self::retained_notice(theme, source, error, cx));
                    }
                    locale.failure_message(error)
                }
            };
            Some(
                theme.card().px(px(18.)).py(px(14.)).child(
                    theme
                        .label(message, 15.)
                        .text_color(Tone::Rose.text(theme))
                        .min_w_0(),
                ),
            )
        })
        .collect()
    }

    fn retained_notice(
        theme: Theme,
        source: RefreshSource,
        failure: &Failure,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        let code = failure.code.clone();
        row()
            .gap(px(8.))
            .items_center()
            .w_full()
            .px(px(8.))
            .child(
                theme
                    .caption(locale.failure_message(failure))
                    .flex_1()
                    .min_w_0()
                    .text_color(Tone::Peach.text(theme)),
            )
            .child(
                Button::new("retry-retained-scan", locale.text(Text::Retry))
                    .style(ButtonStyle::Quiet)
                    .compact()
                    .on_press(cx.listener(|this, (), _, cx| {
                        // Identical scan failures intentionally produce no new snapshot.
                        // Acknowledge only the request and leave the last result in place.
                        if this.refresh_retained_receives(cx) {
                            this.notify(Text::RetainedScanRequested, cx);
                        }
                    })),
            )
            .child(
                Button::new("dismiss-retained-scan", "")
                    .icon(Icon::Close)
                    .style(ButtonStyle::Ghost)
                    .compact()
                    .tooltip(locale.text(Text::CloseNotice))
                    .on_press(cx.listener(move |this, (), _, cx| {
                        tracing::debug!(event = "desktop.retained_notice_hidden", ?source, %code);
                        this.feedback.mute_refresh(source);
                        cx.notify();
                    })),
            )
    }
}

// An external CLI edit can unblock admission without running a desktop setup.
// Re-read only on a recovery edge, even if GPUI skipped the intermediate admitting snapshot.
fn should_recheck_preferences(previous: &Model, current: &Model) -> bool {
    if !current
        .refresh_failures
        .contains_key(&RefreshSource::Preferences)
    {
        return false;
    }
    if current.setup != previous.setup
        && matches!(current.setup, windshare_host::Setup::Finished { .. })
    {
        return true;
    }
    let passed_config = |op: &windshare_host::Operation| {
        op.share().is_some_and(|share| {
            matches!(
                share.state,
                ShareState::Preparing { .. }
                    | ShareState::Sharing { .. }
                    | ShareState::AwaitingAuthorization { .. }
                    | ShareState::AwaitingNetwork { .. }
            )
        })
    };
    // Published operations keep their positions unless a previous row was removed.
    current.operations.iter().enumerate().any(|(index, op)| {
        if !passed_config(op) {
            return false;
        }
        let prior = previous
            .operations
            .get(index)
            .filter(|old| old.id == op.id)
            .or_else(|| previous.operations.iter().find(|old| old.id == op.id));
        !prior.is_some_and(passed_config)
    })
}

#[derive(Debug, PartialEq, Eq)]
enum RuntimeNotice<'a> {
    Closed(&'a str),
    Refresh(RefreshSource, &'a Failure),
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
        // A rejected refresh request has no new scan result. Offer one retry for both.
        if source == RefreshSource::RetainedScan
            && model
                .refresh_failures
                .contains_key(&RefreshSource::RetainedRequest)
        {
            continue;
        }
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
                RuntimeNotice::Refresh(_, other) if same_failure(other, failure))
            })
        {
            continue;
        }
        notices.push(RuntimeNotice::Refresh(source, failure));
    }
    notices
}
