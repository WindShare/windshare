use super::Runtime;
use crate::{
    desktop::Desktop,
    feedback::RuntimeNotice,
    localization::{Text, language},
    model::{Overlay, Page, SettingsSection, ShareSource},
};
use gpui::{Context, Div, prelude::*, px};
use windshare_host::{
    ConfigFailure, Connection, HostAction, Model, RefreshFailure, RefreshSource, ShareState,
    StopKind,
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
        self.feedback
            .refreshes
            .select(
                model,
                self.page,
                self.settings_section,
                rendered_config,
                &[shown, self.feedback.visible_host_failure()],
            )
            .into_iter()
            .map(|notice| match notice {
                RuntimeNotice::Closed(error) => theme.card().px(px(18.)).py(px(14.)).child(
                    theme
                        .label(error.to_string(), 15.)
                        .text_color(Tone::Rose.text(theme))
                        .min_w_0(),
                ),
                RuntimeNotice::Refresh(source, failure) => {
                    Self::refresh_notice(theme, source, failure, cx)
                }
                RuntimeNotice::RecheckDownloads => row().justify_end().child(
                    Self::retained_retry_button(Text::RecheckDownloads, cx).icon(Icon::Refresh),
                ),
            })
            .collect()
    }

    fn refresh_notice(
        theme: Theme,
        source: RefreshSource,
        failure: &RefreshFailure,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        let id = failure.id;
        row()
            .gap(px(8.))
            .items_center()
            .w_full()
            .px(px(8.))
            .child(
                theme
                    .caption(locale.failure_message(&failure.error))
                    .flex_1()
                    .min_w_0()
                    .text_color(Tone::Peach.text(theme)),
            )
            .when(source.is_retained(), |el| {
                el.child(Self::retained_retry_button(Text::Retry, cx))
            })
            .child(
                Button::new(("dismiss-refresh-notice", source as usize), "")
                    .icon(Icon::Close)
                    .style(ButtonStyle::Ghost)
                    .compact()
                    .tooltip(locale.text(Text::CloseNotice))
                    .on_press(cx.listener(move |this, (), _, cx| {
                        if let Runtime::Native(session) = &this.runtime {
                            this.feedback.refreshes.dismiss(session.model(cx), id);
                            cx.notify();
                        }
                    })),
            )
    }

    fn retained_retry_button(label: Text, cx: &Context<Self>) -> Button {
        Button::new("retry-retained-scan", language(cx).text(label))
            .style(ButtonStyle::Quiet)
            .compact()
            .on_press(cx.listener(|this, (), _, cx| {
                // An identical failure may produce no snapshot. A manual retry
                // should reveal the last result until the scan really recovers.
                this.feedback.refreshes.reset_retained();
                if this.refresh_retained_receives(cx) {
                    this.notify(Text::RetainedScanRequested, cx);
                }
                cx.notify();
            }))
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
