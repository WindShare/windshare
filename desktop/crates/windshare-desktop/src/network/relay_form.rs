use super::SetupDialog;
use crate::localization::{Text, language};
use gpui::{App, ClickEvent, Context, Div, KeyboardButton, prelude::*, px};
use windshare_host::{InstallationDecision, InstallationOffer, RelayAccess};
use windshare_ui::{Button, ButtonStyle, Icon, Theme, column, row};

#[derive(Clone, PartialEq, Eq)]
enum RelayAction {
    Connect,
    Resume(String),
    EnterKey,
    Replace(String),
}

impl SetupDialog {
    fn offer(&self, cx: &App) -> Option<&InstallationOffer> {
        let (target, offer) = self.installation.as_ref()?;
        self.matches_relay(target.operation, &target.url, cx)
            .then_some(offer)
    }

    fn relay_action(&self, cx: &App) -> RelayAction {
        let has_key = !self.access_key.read(cx).value().trim().is_empty();
        match self.offer(cx) {
            None => RelayAction::Connect,
            // After an import, a new key is independent of the withdrawn pairing.
            Some(InstallationOffer::Abandon { .. }) if has_key => RelayAction::Connect,
            Some(InstallationOffer::Resume { attempt }) if !has_key => {
                RelayAction::Resume(attempt.clone())
            }
            Some(
                InstallationOffer::Resume { attempt } | InstallationOffer::Replace { attempt },
            ) if has_key => RelayAction::Replace(attempt.clone()),
            Some(_) => RelayAction::EnterKey,
        }
    }

    pub fn submit(&mut self, cx: &mut Context<Self>) {
        self.submit_default(self.relay_action(cx), cx);
    }

    fn submit_default(&mut self, action: RelayAction, cx: &mut Context<Self>) {
        // Enter is the form default even on the focused button. It cannot discard a claimed key.
        if !matches!(action, RelayAction::Replace(_)) {
            self.submit_action(action, cx);
        }
    }

    fn submit_action(&mut self, action: RelayAction, cx: &mut Context<Self>) {
        let access_key = self.access_key.read(cx).value().trim().to_owned();
        let access = match action {
            RelayAction::EnterKey => return,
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

    fn recovery_actions(offer: &InstallationOffer, blocked: bool, cx: &Context<Self>) -> Div {
        let button = |id: &'static str, label, decision: fn(String) -> InstallationDecision| {
            let presented = offer.clone();
            Button::new(id, language(cx).text(label))
                .compact()
                .style(ButtonStyle::Quiet)
                .disabled(blocked)
                .on_press(cx.listener(move |this, (), _, cx| {
                    if this.offer(cx) == Some(&presented) {
                        let choice = decision(presented.attempt().to_owned());
                        this.submit_with_access(RelayAccess::Installation(choice), cx);
                    }
                }))
        };
        row()
            .gap(px(8.))
            .flex_wrap()
            .when(
                matches!(offer, InstallationOffer::Resume { .. }),
                |actions| {
                    actions.child(button(
                        "restart-relay-pairing",
                        Text::RestartPairing,
                        |attempt| InstallationDecision::Restart { attempt },
                    ))
                },
            )
            .child(button(
                "abandon-relay-pairing",
                Text::AbandonInstallation,
                |attempt| InstallationDecision::Abandon { attempt },
            ))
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
            RelayAction::Resume(_) => Text::ContinueSaving,
            RelayAction::EnterKey => Text::UseRelayKey,
            RelayAction::Replace(_) => Text::ReplacePairingWithKey,
        };
        let input_ready = self.input_submittable(cx) && action != RelayAction::EnterKey;
        let submit = cx.listener(move |this, event: &ClickEvent, _, cx| {
            let current = this.relay_action(cx);
            if current != action {
                return;
            }
            match event {
                ClickEvent::Keyboard(key) if key.button == KeyboardButton::Enter => {
                    this.submit_default(current, cx);
                }
                _ => this.submit_action(current, cx),
            }
        });
        let offer = self.offer(cx);
        let address = column()
            .gap(px(7.))
            .child(theme.caption(locale.text(Text::RelayAddress)))
            .child(self.relay.clone());
        if let Some(offer @ InstallationOffer::UnverifiedMount { .. }) = offer {
            return column().gap(px(16.)).child(address).child(
                row()
                    .gap(px(8.))
                    .flex_wrap()
                    .child(Self::recovery_actions(offer, blocked, cx))
                    .child(Self::back_button(busy, close_on_back, cx)),
            );
        }
        column()
            .gap(px(16.))
            .child(address)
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
                            .on_press_with_event(submit),
                    )
                    .when(offer.is_some(), |actions| {
                        actions.child(
                            Button::new("pairing-options", "")
                                .icon(Icon::More)
                                .tooltip(locale.text(Text::RelayActions))
                                .style(ButtonStyle::Secondary)
                                .disabled(blocked)
                                .on_press(cx.listener(|this, (), _, cx| {
                                    this.show_recovery_actions = !this.show_recovery_actions;
                                    cx.notify();
                                })),
                        )
                    })
                    .child(Self::back_button(busy, close_on_back, cx)),
            )
            .when_some(
                offer.filter(|_| self.show_recovery_actions),
                |panel, offer| panel.child(Self::recovery_actions(offer, blocked, cx)),
            )
    }
}
