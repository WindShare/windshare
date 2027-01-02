use super::{
    SharePublication,
    intro::IntroFrame,
    link_views::{CopySurface, LINK_PANEL_WIDTH, link_columns, share_summary},
    notice::result_notice,
    qr_slot::{Arrival, QrSlot},
    stage_height,
};
use crate::{
    desktop::Desktop,
    layout::FlowLayout,
    localization::{Language, Text, language},
    model::{Action, Share, ShareState},
    motion::ShareAnimation,
};
use gpui::{
    Animation, AnimationExt, Div, SpringAnimation, SpringConfig, SpringPlayback, Window,
    ease_out_quint, prelude::*, px,
};
use std::time::Duration;
use windshare_ui::{
    ButtonStyle, COMPACT_BUTTON_HEIGHT, Icon, MOTION_MS, Theme, Tone, column, icon, row,
};

const RESULT_SECTION_GAP: f32 = 24.;
// Keep the same space for the idle limit and its inline choices. The stop
// button must not move under the pointer when switching between them.
const POLICY_MIN_WIDTH: f32 = 256.;
const SETTLED_PANEL_WIDTH: f32 = 540.;
// Critical damping lets readiness arrive softly without overshooting opacity.
const READINESS_FADE: SpringConfig = SpringConfig::new(400., 40., 1.);

impl Desktop {
    pub(super) fn share_result(
        &self,
        theme: Theme,
        share: &Share,
        layout: FlowLayout,
        intro: IntroFrame,
        window: &Window,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        // Until its run is revealed the card says nothing newer than
        // "preparing", so the status, the copy action and the code all turn on
        // the beat the entrance finishes instead of trickling in under the flight.
        let revealed = intro.revealed();
        let publication = share.live_publication().filter(|_| revealed);
        let link = publication.map(|pub_| pub_.primary(self.browser_trace));
        let traced = publication.is_some_and(|pub_| pub_.is_traced(self.browser_trace));
        let pending = !revealed || matches!(share.state, ShareState::Preparing { .. });
        let playback = if intro.still || !window.is_visible() || !window.is_window_active() {
            SpringPlayback::Completed
        } else {
            SpringPlayback::Running
        };
        let settled = if link.is_some() {
            ResultStatus::Ready { traced }
        } else {
            ResultStatus::Other
        };
        let information = column()
            .opacity(intro.information_presence())
            .child(result_status_reveal(
                theme, share, settled, pending, playback, locale,
            ))
            .child(share_summary(theme, share, Tone::Mint, locale))
            .when(revealed, |el| {
                el.children(result_notice(theme, share, locale))
            })
            .child(self.result_action(share.id, publication, cx).with_spring(
                ("result-action-reveal", share.id),
                readiness_spring(link.is_some(), playback),
                gpui::Styled::opacity,
            ));
        let slot = QrSlot::new(
            ("result-qr", share.id),
            link.and_then(|link| link.qr().ok()).cloned(),
            pending,
            locale.text(Text::QrUnavailable),
        )
        .arrival(match intro.run.animation {
            ShareAnimation::Whirl => Arrival::Whirl(Some(intro.run.wind())),
            ShareAnimation::Paper => Arrival::Fade,
        })
        .anchor(&self.intro_anchors.slot)
        .still(intro.still);
        let card = theme
            .card()
            .w_full()
            .max_w(px(LINK_PANEL_WIDTH))
            .flex_shrink_0()
            .p(px(layout.panel_padding()))
            .gap(px(RESULT_SECTION_GAP))
            .child(link_columns(
                information,
                Self::share_qr(theme, share.id, slot, traced, cx),
            ))
            .children(self.expanded_link(theme, share.id, publication, cx))
            .children(self.expanded_pickup(share.id, cx))
            .child(self.result_footer(theme, share, revealed, link.is_some(), cx));
        // The result's natural height owns scrolling, including expanded links
        // and the stacked QR layout in a narrow window.
        column()
            .relative()
            .w_full()
            .min_h(px(stage_height(layout)))
            .flex_shrink_0()
            .items_center()
            .justify_center()
            .child(
                card.relative()
                    .top(px(intro.card_rise()))
                    .opacity(intro.card_presence()),
            )
            .children(self.intro_layers(theme, intro, layout, cx))
    }

    /// Compact single-column summary for shares that ended without an active link
    /// (for example, a startup or source failure on the sharing page).
    pub(super) fn share_settled(
        &self,
        theme: Theme,
        share: &Share,
        layout: FlowLayout,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        let failed = matches!(share.state, ShareState::Failed { .. });
        let card = theme
            .card()
            .w_full()
            .max_w(px(SETTLED_PANEL_WIDTH))
            .flex_shrink_0()
            .p(px(layout.panel_padding()))
            .gap(px(RESULT_SECTION_GAP))
            .child(settled_status(theme, share, failed, locale))
            .child(share_summary(theme, share, share.visual_tone(), locale))
            .children(result_notice(theme, share, locale))
            .child(self.settled_footer(theme, share, failed, cx))
            .with_animation(
                ("share-settled", share.id),
                Animation::new(Duration::from_millis(if cx.reduce_motion() {
                    1
                } else {
                    MOTION_MS
                }))
                .with_easing(ease_out_quint()),
                gpui::Styled::opacity,
            );
        column()
            .relative()
            .w_full()
            .min_h(px(stage_height(layout)))
            .flex_shrink_0()
            .items_center()
            .justify_center()
            .child(card)
    }

    fn settled_footer(&self, theme: Theme, share: &Share, failed: bool, cx: &Context<Self>) -> Div {
        let locale = language(cx);
        let requires_new = share.requires_new_selection();
        let new_share = Self::button(
            "settled-new-share",
            locale.text(Text::NewShare),
            Icon::Plus,
            if failed && !requires_new {
                ButtonStyle::Secondary
            } else {
                ButtonStyle::Primary
            },
            Action::NewShare,
            cx,
        );
        let footer = row()
            .justify_end()
            .flex_wrap()
            .gap(px(8.))
            .pt(px(16.))
            .border_t_1()
            .border_color(theme.border());
        if requires_new {
            return footer.child(new_share.focus_handle(&self.primary_focus));
        }
        let (control_text, control_icon, control_action) = share.control();
        let control = Self::button(
            "settled-control",
            locale.text(control_text),
            control_icon,
            if failed {
                ButtonStyle::Primary
            } else {
                ButtonStyle::Secondary
            },
            control_action,
            cx,
        );
        footer.child(if failed {
            row()
                .gap(px(8.))
                .child(new_share)
                .child(control.focus_handle(&self.primary_focus))
        } else {
            row()
                .gap(px(8.))
                .child(control)
                .child(new_share.focus_handle(&self.primary_focus))
        })
    }

    fn result_footer(
        &self,
        theme: Theme,
        share: &Share,
        revealed: bool,
        ready: bool,
        cx: &Context<Self>,
    ) -> Div {
        let controls = row()
            .min_h(px(COMPACT_BUTTON_HEIGHT))
            .gap(px(4.))
            .flex_shrink_0()
            .when(revealed, |el| el.child(Self::share_control(share, cx)))
            // New share leaves the current share running. Until publication the
            // only way back is to cancel the pending operation.
            .when(ready, |el| {
                el.child(
                    Self::button(
                        "share-again",
                        language(cx).text(Text::NewShare),
                        Icon::Plus,
                        ButtonStyle::Secondary,
                        Action::NewShare,
                        cx,
                    )
                    .compact(),
                )
            });
        row()
            .justify_end()
            .flex_wrap()
            .gap(px(4.))
            .pt(px(16.))
            .border_t_1()
            .border_color(theme.border())
            .when(ready, |el| {
                el.children(
                    self.idle_policy(theme, share, cx)
                        .map(|policy| policy.flex_1().min_w(px(POLICY_MIN_WIDTH))),
                )
            })
            .child(controls)
    }

    fn result_action(
        &self,
        id: usize,
        publication: Option<&SharePublication>,
        cx: &Context<Self>,
    ) -> Div {
        column()
            .w_full()
            .min_w_0()
            .gap(px(8.))
            .child(
                self.share_copy_button(id, CopySurface::Panel(publication), cx)
                    .focus_handle(&self.primary_focus),
            )
            .child(
                column()
                    .min_h(px(COMPACT_BUTTON_HEIGHT))
                    .when(publication.is_some(), |el| {
                        el.child(self.share_link_disclosure(id, cx))
                    }),
            )
    }
}

fn readiness_spring(ready: bool, playback: SpringPlayback) -> SpringAnimation<f32> {
    SpringAnimation::new(READINESS_FADE)
        .to(if ready { 1. } else { 0. })
        .playback(playback)
}

fn result_status_reveal(
    theme: Theme,
    share: &Share,
    settled: ResultStatus,
    pending: bool,
    playback: SpringPlayback,
    locale: Language,
) -> impl IntoElement {
    let settled_status = result_status(theme, share, settled, locale);
    let preparing_status = result_status(theme, share, ResultStatus::Preparing, locale);
    column().relative().with_spring(
        ("result-status-reveal", share.id),
        readiness_spring(!pending, playback),
        move |el, presence| {
            // Only the changing status crossfades; the filename and its
            // geometry stay fixed, including when the link arrives late.
            el.child(settled_status.opacity(presence)).child(
                preparing_status
                    .absolute()
                    .top_0()
                    .left_0()
                    .opacity(1. - presence),
            )
        },
    )
}

#[derive(Clone, Copy)]
enum ResultStatus {
    Preparing,
    Ready { traced: bool },
    Other,
}

fn result_status(theme: Theme, share: &Share, state: ResultStatus, locale: Language) -> Div {
    let (status, tone) = share.status();
    let (symbol, text, color, traced) = match state {
        ResultStatus::Ready { traced } => (Icon::Check, Text::LinkReady, tone.text(theme), traced),
        ResultStatus::Preparing => (Icon::Link, Text::PreparingLink, theme.muted_text(), false),
        ResultStatus::Other => (Icon::Link, status, tone.text(theme), false),
    };
    let ready = matches!(state, ResultStatus::Ready { .. });
    let status = row()
        .gap(px(5.))
        .h(px(28.))
        .flex_shrink_0()
        .px(px(10.))
        .rounded_full()
        .bg(if ready {
            tone.surface(theme)
        } else {
            Tone::Neutral.surface(theme)
        })
        .child(icon(symbol, 15.).text_color(color))
        .child(theme.label(locale.text(text), 13.).text_color(color));
    row()
        .flex_wrap()
        .gap_x(px(12.))
        .gap_y(px(6.))
        .child(status)
        .when(traced, |el| {
            el.child(theme.badge(locale.text(Text::BrowserTrace), Tone::Lavender))
        })
        .when(ready, |el| {
            el.child(
                theme
                    .caption(locale.text(Text::KeepOpenToReceive))
                    .text_size(px(13.)),
            )
        })
}

fn settled_status(theme: Theme, share: &Share, failed: bool, locale: Language) -> Div {
    let (status_text, status_tone) = share.status();
    let color = status_tone.text(theme);
    row()
        .gap(px(7.))
        .child(if failed {
            icon(Icon::Alert, 16.).text_color(color).into_any_element()
        } else {
            theme.dot(status_tone).into_any_element()
        })
        .child(theme.caption(locale.text(status_text)).text_color(color))
}
