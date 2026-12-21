use crate::{
    desktop::Desktop,
    live::{HostStore, Runtime},
    localization::{Language, Text, language},
};
use gpui::{App, Context, Div, Entity, prelude::*, px};
use windshare_host::{ApprovalLimit, ServiceLogin, Setup, SetupStep};
use windshare_ui::{Button, ButtonStyle, Icon, Theme, Tone, column, row};

pub(super) fn setup_return_panel(
    theme: Theme,
    setup: &Setup,
    original_share_name: Option<&str>,
    return_button: Button,
    cx: &App,
) -> Div {
    let locale = language(cx);
    let progress = match setup {
        Setup::Running {
            step:
                SetupStep::AwaitingApproval { retrying: true, .. }
                | SetupStep::Installing { retrying: true },
            ..
        } => Text::RetryingRelayConsole,
        Setup::Running {
            step: SetupStep::ConfirmConsole { .. } | SetupStep::AwaitingApproval { .. },
            ..
        } => Text::AuthorizationRequired,
        Setup::Running {
            step: SetupStep::Installing { .. },
            ..
        } => Text::InstallingRelay,
        Setup::Cancelling { .. } => Text::CancellingSetup,
        Setup::Failed { .. } | Setup::CancelFailed { .. } => Text::SetupNeedsAttention,
        _ => Text::ConnectingRelay,
    };
    column()
        .gap(px(12.))
        .child(theme.caption(locale.text(progress)))
        .when_some(original_share_name, |view, name| {
            view.child(theme.label(Language::safe_display_name(name), 16.))
        })
        .child(return_button)
}

pub(super) fn setup_progress_panel<V: 'static>(
    theme: Theme,
    setup: &Setup,
    host: Option<&Entity<HostStore>>,
    primary_action: Option<Button>,
    guest: impl FnOnce(&Context<V>) -> Button,
    cancel_button: impl FnOnce(Text, &Context<V>) -> Button,
    cx: &Context<V>,
) -> Div {
    let locale = language(cx);
    let mut panel = column().gap(px(12.));
    match setup {
        Setup::Failed { error, .. } | Setup::CancelFailed { error, .. } => {
            panel = panel.child(
                theme
                    .label(locale.setup_failure_message(setup, error), 15.)
                    .text_color(Tone::Rose.text(theme)),
            );
        }
        Setup::Cancelling { .. } => {
            panel = panel.child(theme.caption(locale.text(Text::CancellingSetup)));
        }
        Setup::Running {
            context,
            step: SetupStep::ConfirmConsole { prompt },
        } => {
            let host = host.cloned();
            let id = context.id.clone();
            panel = panel.child(theme.heading(locale.text(Text::ConsoleConfirmation), 17.));
            for (label, value) in [
                (Text::RelayAddress, &prompt.relay_base_url),
                (Text::ConsoleWebsite, &prompt.console_origin),
                (Text::ConsoleDeviceName, &prompt.device_name),
            ] {
                panel = panel.child(
                    column()
                        .min_w_0()
                        .gap(px(3.))
                        .child(theme.caption(locale.text(label)))
                        .child(theme.label(value.clone(), 15.).min_w_0()),
                );
            }
            panel = panel
                .child(theme.caption(locale.text(Text::RememberConsole)))
                .child(
                    Button::new("confirm-console", locale.text(Text::ContinuePairing))
                        .icon(Icon::External)
                        .style(ButtonStyle::Primary)
                        .disabled(
                            host.as_ref()
                                .is_none_or(|host| host.read(cx).selection_disabled()),
                        )
                        .on_press(move |(), _, cx| {
                            if let Some(host) = &host {
                                host.update(cx, |store, cx| store.confirm_console(&id, cx));
                            }
                        }),
                );
        }
        Setup::Running {
            step:
                SetupStep::AwaitingApproval {
                    approval,
                    retrying,
                    last_approval_limit,
                },
            ..
        } => {
            let url = approval.verification_url.clone();
            if let Some(ServiceLogin::Available { url: login, host }) = &approval.service_login {
                let login = login.clone();
                panel = panel
                    .child(theme.label(host.clone(), 15.))
                    .child(theme.caption(locale.text(Text::ServiceCodeDetail)))
                    .child(theme.heading(approval.user_code.clone(), 18.))
                    .child(
                        row()
                            .gap(px(8.))
                            .flex_wrap()
                            .child(
                                Button::new("service-login", locale.text(Text::ServiceLogin))
                                    .icon(Icon::External)
                                    .style(ButtonStyle::Primary)
                                    .on_press(move |(), _, cx| cx.open_url(&login)),
                            )
                            .child(
                                Button::new("approve-owner", locale.text(Text::ApproveAsOwner))
                                    .icon(Icon::Shield)
                                    .style(ButtonStyle::Quiet)
                                    .on_press(move |(), _, cx| cx.open_url(&url)),
                            ),
                    );
            } else {
                let detail = match approval.service_login {
                    Some(ServiceLogin::Checking) => Text::ServiceLoginChecking,
                    Some(ServiceLogin::Unavailable) => Text::ServiceLoginUnavailable,
                    _ => Text::RelayApprovalDetail,
                };
                panel = panel.child(theme.caption(locale.text(detail))).child(
                    row()
                        .gap(px(12.))
                        .child(theme.heading(approval.user_code.clone(), 18.))
                        .child(
                            Button::new("approve-device", locale.text(Text::ApproveDevice))
                                .icon(Icon::External)
                                .style(ButtonStyle::Primary)
                                .on_press(move |(), _, cx| cx.open_url(&url)),
                        ),
                );
            }

            if let Some(limit) = last_approval_limit {
                let guidance = match limit {
                    ApprovalLimit::Account => Text::ApprovalAccountFull,
                    ApprovalLimit::Node => Text::ApprovalNodeFull,
                };
                panel = panel.child(theme.caption(locale.text(guidance)));
            }
            if *retrying {
                panel = panel.child(theme.caption(locale.text(Text::RetryingRelayConsole)));
            }
            if approval.guest_available {
                panel = panel.child(guest(cx));
            }
        }
        Setup::Running {
            step: SetupStep::Installing { retrying },
            ..
        } => {
            let status = if *retrying {
                Text::RetryingRelayConsole
            } else {
                Text::InstallingRelay
            };
            panel = panel.child(theme.caption(locale.text(status)));
        }
        Setup::Running { .. } => {
            panel = panel.child(theme.caption(locale.text(Text::ConnectingRelay)));
        }
        _ => return panel,
    }
    let cancel_label = if setup.can_retry_revocation() {
        Text::RetryRevocation
    } else if matches!(setup, Setup::CancelFailed { .. }) {
        Text::RetrySetupCancellation
    } else {
        Text::CancelSetup
    };
    let cancel = cancel_button(cancel_label, cx);
    if let Some(primary) = primary_action {
        panel.child(row().gap(px(8.)).flex_wrap().child(primary).child(cancel))
    } else {
        panel.child(cancel)
    }
}

impl Desktop {
    fn setup_cancel_disabled(&self, cx: &App) -> bool {
        match &self.runtime {
            Runtime::Native(session) => {
                let store = session.host.read(cx);
                store.selection_disabled() || !store.model().can_cancel_current_setup()
            }
            Runtime::Preview(_) => true,
        }
    }

    fn setup_guest_disabled(&self, cx: &App) -> bool {
        match &self.runtime {
            Runtime::Native(session) => {
                let store = session.host.read(cx);
                store.selection_disabled() || !store.model().can_guest_current_setup()
            }
            Runtime::Preview(_) => true,
        }
    }

    pub fn community_paused_notice(&self, theme: Theme, cx: &Context<Self>) -> Option<Div> {
        if !self.community_notice.visible() {
            return None;
        }
        let locale = language(cx);
        Some(
            theme
                .card()
                .px(px(18.))
                .py(px(14.))
                .border_color(Tone::Peach.accent(theme).opacity(0.45))
                .child(
                    row()
                        .gap(px(12.))
                        .justify_between()
                        .child(
                            row()
                                .flex_1()
                                .min_w_0()
                                .gap(px(10.))
                                .child(theme.dot(Tone::Peach))
                                .child(
                                    theme
                                        .label(locale.text(Text::CommunityPaused), 14.)
                                        .flex_1()
                                        .min_w_0(),
                                ),
                        )
                        .child(
                            Button::new(
                                "dismiss-community-paused-notice",
                                locale.text(Text::GotIt),
                            )
                            .style(ButtonStyle::Quiet)
                            .compact()
                            .on_press(cx.listener(
                                |this, (), window, cx| {
                                    this.dispatch(
                                        crate::model::Action::DismissCommunityNotice,
                                        window,
                                        cx,
                                    );
                                },
                            )),
                        ),
                ),
        )
    }

    pub fn setup_cancellation_notice(&self, theme: Theme, error: &str, cx: &Context<Self>) -> Div {
        theme
            .card()
            .p(px(18.))
            .gap(px(12.))
            .child(
                theme
                    .label(error.to_owned(), 15.)
                    .text_color(Tone::Rose.text(theme)),
            )
            .child(
                Button::new(
                    "retry-setup-cancellation",
                    language(cx).text(Text::RetrySetupCancellation),
                )
                .icon(Icon::Refresh)
                .style(ButtonStyle::Secondary)
                .disabled(self.setup_cancel_disabled(cx))
                .on_press(cx.listener(|this, (), _, cx| {
                    this.cancel_sharing_setup(cx);
                    cx.notify();
                })),
            )
    }

    pub(crate) fn setup_return_for_context(
        &self,
        theme: Theme,
        setup: &Setup,
        context: &windshare_host::SetupContext,
        cx: &Context<Self>,
    ) -> Div {
        let original = self.shares.iter().find(|share| {
            matches!(&share.source, crate::model::ShareSource::Native { operation_id } if operation_id == &context.operation_id)
        });
        let button = Button::new(
            "return-to-running-setup",
            language(cx).text(Text::ReturnToSetup),
        )
        .icon(Icon::Settings)
        .style(ButtonStyle::Secondary)
        .on_press(cx.listener(|this, (), window, cx| {
            this.return_to_sharing_setup(window, cx);
            cx.notify();
        }));
        setup_return_panel(
            theme,
            setup,
            original.map(|share| share.name.as_str()),
            button,
            cx,
        )
    }

    pub(super) fn setup_progress(
        &self,
        theme: Theme,
        setup: &Setup,
        can_resume: bool,
        cx: &Context<Self>,
    ) -> Div {
        let guest_disabled = self.setup_guest_disabled(cx);
        let cancel_disabled = self.setup_cancel_disabled(cx);
        let primary_action = can_resume.then(|| {
            Button::new(
                "resume-paused-setup",
                language(cx).text(Text::ResumePairing),
            )
            .icon(Icon::Arrow)
            .style(ButtonStyle::Primary)
            .disabled(self.network_settings_busy(cx))
            .on_press(cx.listener(|this, (), window, cx| {
                this.resume_paused_relay_setup(window, cx);
                cx.notify();
            }))
        });
        setup_progress_panel(
            theme,
            setup,
            match &self.runtime {
                Runtime::Native(session) => Some(&session.host),
                Runtime::Preview(_) => None,
            },
            primary_action,
            |cx| {
                Button::new("connect-as-guest", language(cx).text(Text::ConnectAsGuest))
                    .style(ButtonStyle::Quiet)
                    .disabled(guest_disabled)
                    .on_press(cx.listener(|this, (), _, cx| {
                        this.guest_sharing_setup(cx);
                        cx.notify();
                    }))
            },
            |label, cx| {
                Button::new("cancel-sharing-setup", language(cx).text(label))
                    .icon(Icon::Close)
                    .style(ButtonStyle::Secondary)
                    .disabled(cancel_disabled)
                    .on_press(cx.listener(|this, (), _, cx| {
                        this.cancel_sharing_setup(cx);
                        cx.notify();
                    }))
            },
            cx,
        )
    }
}
