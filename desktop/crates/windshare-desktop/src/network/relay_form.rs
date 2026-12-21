use super::SetupDialog;
use crate::localization::{Text, language};
use gpui::{App, Context, Div, prelude::*, px};
use windshare_host::{InstallationDecision, RelayAccess, Setup};
use windshare_ui::{Button, ButtonStyle, Icon, Theme, column, row};

// Capture the intent shown to the user without retaining a key in the view.
#[derive(Clone, PartialEq, Eq)]
enum RelayAction {
    Connect,
    Resume(String),
    Replace(String),
}

impl SetupDialog {
    fn interrupted_installation<'a>(&'a self, cx: &'a App) -> Option<&'a str> {
        let Setup::Failed {
            context,
            interrupted_installation,
            error,
            ..
        } = self.setup(cx)
        else {
            return None;
        };
        if self.visible_failure(cx) != Some(error)
            || context.operation_id != self.operation_id()
            || !self.matches_relay(context.relay_operation?, &context.relay_url, cx)
        {
            return None;
        }
        interrupted_installation.as_deref()
    }

    fn relay_action(&self, cx: &App) -> RelayAction {
        match self.interrupted_installation(cx) {
            None => RelayAction::Connect,
            Some(attempt) if self.access_key.read(cx).value().trim().is_empty() => {
                RelayAction::Resume(attempt.to_owned())
            }
            Some(attempt) => RelayAction::Replace(attempt.to_owned()),
        }
    }

    pub fn submit(&mut self, cx: &mut Context<Self>) {
        let action = self.relay_action(cx);
        // Enter in a text field must never discard a claimed credential.
        if !matches!(action, RelayAction::Replace(_)) {
            self.submit_action(action, cx);
        }
    }

    fn submit_action(&mut self, action: RelayAction, cx: &mut Context<Self>) {
        let access_key = self.access_key.read(cx).value().trim().to_owned();
        let access = match action {
            RelayAction::Connect if access_key.is_empty() => RelayAccess::Pair,
            RelayAction::Connect => RelayAccess::Key { access_key },
            RelayAction::Resume(attempt) => {
                RelayAccess::Installation(InstallationDecision::Resume { attempt })
            }
            RelayAction::Replace(attempt) => {
                RelayAccess::Installation(InstallationDecision::Replace {
                    attempt,
                    access_key,
                })
            }
        };
        self.submit_with_access(access, cx);
    }

    fn recovery_button(
        id: &'static str,
        label: Text,
        style: ButtonStyle,
        attempt: String,
        decision: fn(String) -> InstallationDecision,
        cx: &Context<Self>,
    ) -> Button {
        let on_press = cx.listener(move |this, (), _, cx| {
            if matches!(this.relay_action(cx), RelayAction::Resume(current) if current == attempt) {
                let choice = decision(attempt.clone());
                this.submit_with_access(RelayAccess::Installation(choice), cx);
            }
        });
        Button::new(id, language(cx).text(label))
            .style(style)
            .on_press(on_press)
    }

    pub(super) fn connect_relay_fields(
        &self,
        theme: Theme,
        blocked: bool,
        busy: bool,
        close_on_back: bool,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        let action = self.relay_action(cx);
        let label = match action {
            RelayAction::Connect => self.page.title(),
            RelayAction::Resume(_) => Text::RetrySave,
            RelayAction::Replace(_) => Text::ReplacePairingWithKey,
        };
        let retry = match &action {
            RelayAction::Resume(attempt) => Some(attempt.clone()),
            _ => None,
        };
        let input_ready = self.input_submittable(cx);
        column()
            .gap(px(16.))
            .child(
                column()
                    .gap(px(7.))
                    .child(theme.caption(locale.text(Text::RelayAddress)))
                    .child(self.relay.clone()),
            )
            .child(
                column()
                    .gap(px(7.))
                    .child(theme.caption(locale.text(Text::ServiceKey)))
                    .child(self.access_key.clone()),
            )
            .child(
                row()
                    .gap(px(8.))
                    .flex_wrap()
                    .child(
                        Button::new("connect-relay", locale.text(label))
                            .icon(Icon::Link)
                            .style(ButtonStyle::Primary)
                            .disabled(blocked || !input_ready)
                            .on_press(cx.listener(move |this, (), _, cx| {
                                // The host or the input may have changed since render.
                                if this.relay_action(cx) == action {
                                    this.submit_action(action.clone(), cx);
                                }
                            })),
                    )
                    .when_some(retry, |actions, attempt| {
                        actions
                            .child(
                                Self::recovery_button(
                                    "restart-relay-pairing",
                                    Text::RestartPairing,
                                    ButtonStyle::Secondary,
                                    attempt.clone(),
                                    |attempt| InstallationDecision::Restart { attempt },
                                    cx,
                                )
                                .disabled(blocked),
                            )
                            .child(
                                Self::recovery_button(
                                    "abandon-relay-pairing",
                                    Text::AbandonInstallation,
                                    ButtonStyle::Quiet,
                                    attempt,
                                    |attempt| InstallationDecision::Abandon { attempt },
                                    cx,
                                )
                                .disabled(blocked),
                            )
                    })
                    .child(Self::back_button(busy, close_on_back, cx)),
            )
    }
}
