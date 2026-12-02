use super::{
    SuperShare,
    state::{Action, Redemption},
    visuals,
};
use crate::localization::{Text, language};
use gpui::{Context, Div, prelude::*, px};
use windshare_ui::{ButtonStyle, Icon, Theme, Tone, column, icon, row};

impl SuperShare {
    pub(super) fn redemption_page(
        &self,
        theme: Theme,
        status: Redemption,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        let busy = matches!(status, Redemption::Checking);
        column()
            .w_full()
            .max_w(px(640.))
            .mx_auto()
            .gap(px(24.))
            .child(Self::page_navigation(theme, busy, cx))
            .child(
                column()
                    .py(px(36.))
                    .gap(px(26.))
                    .items_center()
                    .child(visuals::brand_mark(84.))
                    .child(theme.heading(locale.text(Text::SuperRedeemLink), 30.))
                    .child(
                        column()
                            .w_full()
                            .gap(px(18.))
                            .child(self.code.clone())
                            .child(
                                Self::button(
                                    "super-redeem",
                                    locale.text(if busy {
                                        Text::SuperRedeeming
                                    } else {
                                        Text::SuperRedeem
                                    }),
                                    Action::SubmitCode,
                                    cx,
                                )
                                .style(ButtonStyle::Contrast)
                                .large()
                                .disabled(
                                    !self.redemption.can_edit(self.state)
                                        || self.code.read(cx).value().trim().is_empty(),
                                ),
                            )
                            .child(Self::redemption_feedback(theme, status, cx)),
                    ),
            )
    }

    fn redemption_feedback(theme: Theme, status: Redemption, cx: &Context<Self>) -> Div {
        let locale = language(cx);
        let feedback = match status {
            Redemption::Invalid => Some((
                locale.text(Text::SuperCodeInvalid).to_owned(),
                Icon::Alert,
                Tone::Rose,
            )),
            Redemption::Unavailable => Some((
                locale.text(Text::SuperCodeUnavailable).to_owned(),
                Icon::Refresh,
                Tone::Peach,
            )),
            Redemption::AlreadyLongTerm => Some((
                locale.text(Text::SuperAlreadyLongTerm).to_owned(),
                Icon::Check,
                Tone::Mint,
            )),
            Redemption::RateLimited {
                retry_after_seconds: None,
            } => Some((
                locale.text(Text::SuperTryLater).to_owned(),
                Icon::Refresh,
                Tone::Peach,
            )),
            Redemption::RateLimited {
                retry_after_seconds: Some(retry_after_seconds),
            } => Some((
                locale
                    .text(Text::SuperCodeRateLimited)
                    .replace("{seconds}", &retry_after_seconds.to_string()),
                Icon::Refresh,
                Tone::Peach,
            )),
            Redemption::Ready | Redemption::Checking => None,
        };
        column()
            .w_full()
            .min_h(px(32.))
            .items_center()
            .justify_center()
            .when(matches!(status, Redemption::Checking), |el| {
                el.child(visuals::progress(theme, cx.reduce_motion()))
            })
            .when_some(feedback, |el, (text, symbol, tone)| {
                el.child(
                    row()
                        .max_w_full()
                        .min_w_0()
                        .justify_center()
                        .gap(px(8.))
                        .child(icon(symbol, 16.).text_color(tone.text(theme)))
                        .child(
                            theme
                                .label(text, 15.)
                                .min_w_0()
                                .text_color(tone.text(theme)),
                        ),
                )
            })
    }
}
