use super::{SetupPage, dialog_host::RelayTarget};
use crate::{
    desktop::Desktop,
    live::Runtime,
    localization::{Text, language},
    model::{Page, SettingsSection, SharingSetupTarget},
};
use gpui::{Context, Div, Focusable, Task, Window, prelude::*, px};
use std::collections::BTreeMap;
use windshare_host::{
    InstallationDecision, InstallationOffer, PendingRelay, RelayAccess, RelayOperation,
    RelayPreferences, RelayRecovery, RevocationRef,
};
use windshare_ui::{Button, ButtonStyle, Icon, Theme, Tone, column, row};

#[derive(Default)]
pub(super) struct RecoveryState {
    view: Option<Result<RelayRecovery, ()>>,
    read: Option<Task<()>>,
    retries: BTreeMap<RevocationRef, Retry>,
    pub(super) expanded: Option<String>,
}

#[derive(PartialEq, Eq, PartialOrd, Ord)]
enum Retry {
    Failed,
    Sending,
}

impl RecoveryState {
    pub(super) const fn has_pending(&self) -> bool {
        matches!(self.view, Some(Ok(ref view)) if !view.relays.is_empty())
    }

    pub(super) fn installation(&self, url: &str) -> Option<&InstallationOffer> {
        let (_, relay) = self.find(url)?;
        relay.installation.as_ref()
    }

    fn retry_status(&self, refs: &[RevocationRef]) -> Option<&Retry> {
        // Keep the row busy while any of its receipts is in flight. After a
        // partial success only the remaining receipts retain failure feedback.
        refs.iter().filter_map(|key| self.retries.get(key)).max()
    }

    fn find(&self, url: &str) -> Option<(usize, &PendingRelay)> {
        let view = self.view.as_ref()?.as_ref().ok()?;
        view.relays
            .iter()
            .enumerate()
            .find(|(_, item)| item.relay_url == url)
    }
}

impl Desktop {
    pub(crate) fn leave_relay_recovery(&mut self) {
        let state = &mut self.network_ui.recovery;
        state.read = None;
        state.view = None;
        state.retries.retain(|_, status| *status == Retry::Sending);
    }

    pub(crate) fn refresh_relay_recovery(&mut self, cx: &Context<Self>) {
        if self.page != Page::Settings || self.settings_section != SettingsSection::Network {
            return;
        }
        let Runtime::Native(session) = &self.runtime else {
            return;
        };
        let controller = session.controller(cx).clone();
        // Replacing the task drops the old receiver. A slow read begun before
        // a setup committed cannot restore an obsolete offer on this page.
        self.network_ui.recovery.read = Some(cx.spawn(async move |view, cx| {
            let result = controller.relay_recovery().await.ok_or(());
            let _ = view.update(cx, |this, cx| {
                let state = &mut this.network_ui.recovery;
                if let Ok(current) = &result {
                    state.retries.retain(|key, retry| {
                        *retry == Retry::Sending
                            || current
                                .relays
                                .iter()
                                .any(|item| item.revocations.contains(key))
                    });
                }
                state.view = Some(result);
                cx.notify();
            });
        }));
    }

    fn retry_relay_revocations(
        &mut self,
        url: &str,
        refs: &[RevocationRef],
        cx: &mut Context<Self>,
    ) {
        let Runtime::Native(session) = &self.runtime else {
            return;
        };
        let state = &mut self.network_ui.recovery;
        if refs.is_empty()
            || state.retry_status(refs) == Some(&Retry::Sending)
            || state
                .find(url)
                .is_none_or(|(_, item)| item.revocations != refs)
        {
            return;
        }
        let refs = refs.to_vec();
        for key in &refs {
            state.retries.insert(key.clone(), Retry::Sending);
        }
        // The row now owns feedback for this retry. A prior setup's warning
        // must not remain visible once its receipt has been cleared.
        if let Some(context) = session.model(cx).setup.context()
            && context.relay_url == url
            && self.network_ui.inline_request_id.as_ref() == Some(&context.id)
        {
            self.network_ui.inline_request_id = None;
        }
        let controller = session.controller(cx).clone();
        cx.notify();
        cx.spawn(async move |view, cx| {
            let ok = controller.retry_relay_revocations(refs.clone()).await;
            let _ = view.update(cx, |this, cx| {
                let retries = &mut this.network_ui.recovery.retries;
                for key in refs {
                    if ok {
                        retries.remove(&key);
                    } else {
                        retries.insert(key, Retry::Failed);
                    }
                }
                this.refresh_relay_recovery(cx);
                cx.notify();
            });
        })
        .detach();
    }

    fn apply_installation(
        &mut self,
        url: &str,
        offer: &InstallationOffer,
        action: fn(String) -> InstallationDecision,
        cx: &mut Context<Self>,
    ) {
        if self.network_settings_busy(cx)
            || self.network_ui.recovery.installation(url) != Some(offer)
        {
            return;
        }
        let Runtime::Native(session) = &self.runtime else {
            return;
        };
        let host = session.host.clone();
        self.network_ui.clear_transient();
        let access = RelayAccess::Installation(action(offer.attempt().to_owned()));
        self.network_ui.inline_request_id = Some(host.update(cx, |host, cx| {
            host.submit_relay_setup("", RelayOperation::AddProfile, url.to_owned(), access, cx)
        }));
        cx.notify();
    }

    fn enter_replacement_key(
        &mut self,
        url: String,
        offer: InstallationOffer,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        if self.network_settings_busy(cx) {
            return;
        }
        self.network_ui.clear_transient();
        let operation = RelayOperation::AddProfile;
        let dialog = self.open_setup_dialog(
            SharingSetupTarget::Defaults,
            SetupPage::Relay(operation),
            Some(url.clone()),
            window,
            cx,
        );
        dialog.update(cx, |dialog, cx| {
            dialog.installation = Some((RelayTarget { operation, url }, offer));
            window.focus(&dialog.access_key.read(cx).focus_handle(cx), cx);
            cx.notify();
        });
    }

    pub(super) fn append_relay_recovery(
        &self,
        mut card: Div,
        theme: Theme,
        prefs: &RelayPreferences,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        let Some(result) = &self.network_ui.recovery.view else {
            return card;
        };
        let Ok(view) = result else {
            return card.child(
                row()
                    .gap(px(10.))
                    .flex_wrap()
                    .child(
                        theme
                            .caption(locale.text(Text::RelayRecoveryFailed))
                            .text_color(Tone::Peach.text(theme)),
                    )
                    .child(
                        Button::new("retry-relay-recovery", locale.text(Text::Retry))
                            .compact()
                            .style(ButtonStyle::Secondary)
                            .on_press(
                                cx.listener(|this, (), _, cx| this.refresh_relay_recovery(cx)),
                            ),
                    ),
            );
        };
        // The first installation isn't a saved relay yet. It cannot consume
        // an active slot or acquire a preference toggle until it commits.
        for (index, item) in view.relays.iter().enumerate() {
            if !prefs.relays.iter().any(|relay| relay.url == item.relay_url) {
                card = card.child(self.recovery_row(theme, index, item, false, cx));
            }
        }
        if !view.damaged_records.is_empty() {
            card = card.child(
                theme
                    .caption(locale.text(Text::DamagedRelayRecord))
                    .text_color(Tone::Peach.text(theme)),
            );
            for record in &view.damaged_records {
                card = card.child(theme.caption(record.clone()));
            }
        }
        card
    }

    pub(super) fn saved_relay_recovery(
        &self,
        url: &str,
        theme: Theme,
        cx: &Context<Self>,
    ) -> Option<Div> {
        let (index, item) = self.network_ui.recovery.find(url)?;
        Some(self.recovery_row(theme, index, item, true, cx))
    }

    fn recovery_row(
        &self,
        theme: Theme,
        index: usize,
        item: &PendingRelay,
        saved: bool,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        let mut panel = column()
            .gap(px(8.))
            .rounded(px(10.))
            .bg(theme.inset())
            .px(px(12.))
            .py(px(10.));
        if !saved {
            panel = panel.child(
                theme
                    .label(super::relay_preferences::relay_label(&item.relay_url), 15.)
                    .min_w_0()
                    .line_clamp(2),
            );
        }
        if let Some(offer) = &item.installation {
            panel = panel.child(self.installation_controls(
                index,
                &item.relay_url,
                offer,
                saved,
                theme,
                cx,
            ));
        }
        if !item.revocations.is_empty() {
            let url = item.relay_url.clone();
            let refs = item.revocations.clone();
            let retry = self.network_ui.recovery.retry_status(&refs);
            let sending = retry == Some(&Retry::Sending);
            let notice = if retry == Some(&Retry::Failed) {
                Text::RelayRevocationFailed
            } else {
                Text::RelayRevocationDue
            };
            let label = if sending {
                Text::RetryingRevocation
            } else {
                Text::RetryRevocation
            };
            panel = panel.child(
                row()
                    .gap(px(8.))
                    .flex_wrap()
                    .child(
                        theme
                            .caption(locale.text(notice))
                            .text_color(Tone::Peach.text(theme))
                            .flex_1()
                            .min_w_0(),
                    )
                    .child(
                        Button::new(("retry-revocation", index), locale.text(label))
                            .compact()
                            .style(ButtonStyle::Secondary)
                            .disabled(sending || self.runtime.selection_disabled(cx))
                            .on_press(cx.listener(move |this, (), _, cx| {
                                this.retry_relay_revocations(&url, &refs, cx);
                            })),
                    ),
            );
        }
        panel
    }

    fn installation_controls(
        &self,
        index: usize,
        url: &str,
        offer: &InstallationOffer,
        saved: bool,
        theme: Theme,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        let busy = self.network_settings_busy(cx);
        let expanded = if saved {
            &self.network_ui.expanded_relay
        } else {
            &self.network_ui.recovery.expanded
        };
        let expanded = expanded.as_deref() == Some(url);
        let label = match offer {
            InstallationOffer::Resume { .. } => Text::PendingRelaySave,
            InstallationOffer::Replace { .. } => Text::RelayProfileChanged,
            InstallationOffer::Abandon { .. } => Text::RelayImportReplaced,
            InstallationOffer::UnverifiedMount { .. } => Text::RelayPairingUnverified,
        };
        let action =
            |id: &'static str, label, style, decision: fn(String) -> InstallationDecision| {
                let (url, offer) = (url.to_owned(), offer.clone());
                Button::new((id, index), locale.text(label))
                    .compact()
                    .style(style)
                    .disabled(busy)
                    .on_press(cx.listener(move |this, (), _, cx| {
                        this.apply_installation(&url, &offer, decision, cx);
                    }))
            };
        let mut controls = row()
            .gap(px(8.))
            .flex_wrap()
            .child(theme.caption(locale.text(label)).flex_1().min_w_0());
        match offer {
            InstallationOffer::Resume { .. } => {
                controls = controls.child(action(
                    "continue-install",
                    Text::ContinueSaving,
                    ButtonStyle::Primary,
                    |attempt| InstallationDecision::Resume { attempt },
                ));
            }
            InstallationOffer::Replace { .. } => {
                let (url, offer) = (url.to_owned(), offer.clone());
                controls = controls.child(
                    Button::new(("manual-install", index), locale.text(Text::UseRelayKey))
                        .compact()
                        .style(ButtonStyle::Secondary)
                        .disabled(busy)
                        .on_press(cx.listener(move |this, (), window, cx| {
                            this.enter_replacement_key(url.clone(), offer.clone(), window, cx);
                        })),
                );
            }
            InstallationOffer::Abandon { .. } => {}
            InstallationOffer::UnverifiedMount { .. } => {
                return controls.child(action(
                    "abandon-install",
                    Text::AbandonInstallation,
                    ButtonStyle::Secondary,
                    |attempt| InstallationDecision::Abandon { attempt },
                ));
            }
        }
        if !saved {
            let target = url.to_owned();
            controls = controls.child(
                Button::new(("install-menu", index), "")
                    .icon(Icon::More)
                    .compact()
                    .style(if expanded {
                        ButtonStyle::Secondary
                    } else {
                        ButtonStyle::Ghost
                    })
                    .tooltip(locale.text(Text::RelayActions))
                    .disabled(busy)
                    .on_press(cx.listener(move |this, (), _, cx| {
                        this.network_ui.recovery.expanded = (!expanded).then(|| target.clone());
                        cx.notify();
                    })),
            );
        }
        let mut panel = column().gap(px(8.)).child(controls);
        if expanded {
            let mut more = row().gap(px(8.)).flex_wrap().justify_end();
            if matches!(offer, InstallationOffer::Resume { .. }) {
                more = more.child(action(
                    "restart-install",
                    Text::RestartPairing,
                    ButtonStyle::Secondary,
                    |attempt| InstallationDecision::Restart { attempt },
                ));
            }
            panel = panel.child(more.child(action(
                "abandon-install",
                Text::AbandonInstallation,
                ButtonStyle::Quiet,
                |attempt| InstallationDecision::Abandon { attempt },
            )));
        }

        panel
    }
}
