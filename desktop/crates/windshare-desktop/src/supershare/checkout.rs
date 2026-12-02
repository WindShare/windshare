use super::{
    Copied, SuperShare,
    layout::Stage,
    payments::Payment,
    state::{Action, Confirmation, Plan},
    visuals,
};
use crate::localization::{Text, language};
use gpui::{Context, Div, prelude::*, px};
use windshare_ui::{Button, ButtonStyle, Icon, Theme, Tone, column, icon, row};

const CHECKOUT_MAX_WIDTH: f32 = 760.;
const STACKED_PAYMENT_WIDTH: f32 = 640.;
const SUPPORT_EMAIL: &str = "help@windshare.cc";

impl SuperShare {
    pub(super) fn checkout_page(
        &self,
        theme: Theme,
        stage: Stage,
        plan: Plan,
        payment: Payment,
        confirmation: Confirmation,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        column()
            .w_full()
            .max_w(px(CHECKOUT_MAX_WIDTH))
            .mx_auto()
            .gap(px(18.))
            .child(Self::page_navigation(theme, false, cx))
            .child(
                column()
                    .gap(px(24.))
                    .child(
                        row()
                            .justify_between()
                            .gap(px(20.))
                            .child(
                                column()
                                    .gap(px(6.))
                                    .child(theme.heading(locale.text(Text::SuperPayment), 28.))
                                    .child(theme.label(locale.text(plan.label()), 16.)),
                            )
                            .child(visuals::price(theme, plan.price(), true)),
                    )
                    .child(theme.separator())
                    .child(Self::payment_tabs(
                        theme,
                        payment,
                        confirmation.busy(),
                        stage.content_width < STACKED_PAYMENT_WIDTH,
                        cx,
                    ))
                    .child(self.payment_destination(
                        theme,
                        payment,
                        confirmation.busy(),
                        stage.content_width < STACKED_PAYMENT_WIDTH,
                        cx,
                    ))
                    .child(
                        column()
                            .gap(px(12.))
                            .child(self.confirmation_view(theme, confirmation, cx))
                            .child(self.support_contact(cx)),
                    ),
            )
    }

    pub(super) fn page_navigation(theme: Theme, back_disabled: bool, cx: &Context<Self>) -> Div {
        let locale = language(cx);
        row()
            .justify_between()
            .child(
                Self::button("super-back", locale.text(Text::SuperBack), Action::Back, cx)
                    .style(ButtonStyle::Quiet)
                    .compact()
                    .disabled(back_disabled),
            )
            .child(
                row()
                    .gap(px(8.))
                    .child(icon(Icon::Spark, 16.).text_color(visuals::Finish::new(theme).foil))
                    .child(
                        theme
                            .heading("SuperShare", 18.)
                            .font_family(windshare_ui::FONT),
                    ),
            )
    }

    fn confirmation_view(
        &self,
        theme: Theme,
        confirmation: Confirmation,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        let label = match confirmation {
            Confirmation::Ready => Text::SuperPaid,
            Confirmation::Checking { .. } => Text::SuperConfirming,
            Confirmation::Unconfirmed => Text::SuperRetry,
        };
        column()
            .gap(px(12.))
            .child(
                column()
                    .min_h(px(30.))
                    .items_center()
                    .justify_center()
                    .gap(px(9.))
                    .when(confirmation.busy(), |el| {
                        el.child(visuals::progress(theme, cx.reduce_motion()))
                    })
                    .when(confirmation == Confirmation::Unconfirmed, |el| {
                        el.child(
                            row()
                                .gap(px(8.))
                                .child(icon(Icon::Refresh, 17.).text_color(Tone::Peach.text(theme)))
                                .child(
                                    theme
                                        .label(locale.text(Text::SuperUnconfirmed), 15.)
                                        .text_color(Tone::Peach.text(theme)),
                                ),
                        )
                    }),
            )
            .child(
                Self::button("super-confirm", locale.text(label), Action::Confirm, cx)
                    .style(ButtonStyle::Contrast)
                    .large()
                    .disabled(confirmation.busy())
                    .focus_handle(&self.primary_focus),
            )
    }

    fn support_contact(&self, cx: &Context<Self>) -> Div {
        let locale = language(cx);
        let copied = self.copied == Some(Copied::SupportEmail);
        // Copy rather than opening mailto: so Windows users relying on webmail avoid unconfigured
        // OS mail-handler dialogs.
        row().justify_center().child(
            Button::new(
                "super-support-email",
                if copied {
                    locale.text(Text::Copied)
                } else {
                    SUPPORT_EMAIL
                },
            )
            .icon(if copied { Icon::Check } else { Icon::Mail })
            .style(if copied {
                ButtonStyle::Tinted(Tone::Mint)
            } else {
                ButtonStyle::Quiet
            })
            .compact()
            .tooltip(locale.text(Text::SuperCopySupportEmail))
            .on_press(cx.listener(|this, (), _, cx| this.copy_support_email(cx))),
        )
    }

    fn copy_support_email(&mut self, cx: &mut Context<Self>) {
        tracing::info!(
            event = "supershare.support_email_copied",
            session = std::process::id(),
            email = SUPPORT_EMAIL,
        );
        self.copy_text(SUPPORT_EMAIL, Copied::SupportEmail, cx);
    }
}
