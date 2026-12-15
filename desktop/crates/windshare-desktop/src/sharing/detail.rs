use super::{
    link_views::{LINK_COLUMN_GAP, LINK_PANEL_WIDTH, link_columns_fit},
    notice::{omission_details, status_notice},
    qr_slot::QrSlot,
};
use crate::{
    desktop::Desktop,
    localization::{Language, Text, language},
    model::{Action, Share, ShareState},
    overlays::{OVERLAY_MARGIN, OVERLAY_PADDING},
};
use gpui::{Div, Window, div, prelude::*, px};
use windshare_ui::{ButtonStyle, Icon, Theme, Tone, column, icon, row};

const SETTLED_DETAIL_WIDTH: f32 = 540.;
const QR_LARGE_MIN_SIDE: f32 = 352.;
const QR_LARGE_MODULE_SIDE: f32 = 6.;
const QR_DIALOG_CHROME_HEIGHT: f32 = 330.;

pub fn detail_width(share: Option<&Share>, window: &Window) -> f32 {
    let target = if share.is_some_and(Share::has_link_stage) {
        LINK_PANEL_WIDTH
    } else {
        SETTLED_DETAIL_WIDTH
    };
    target.min(OVERLAY_MARGIN.mul_add(-2., f32::from(window.viewport_size().width)))
}

pub fn enlarged_qr_side(share: &Share, browser_trace: bool, window: &Window) -> f32 {
    let desired = share
        .usable_link(browser_trace)
        .and_then(|link| link.qr().ok())
        .map_or(QR_LARGE_MIN_SIDE, |code| {
            code.side_for_modules(QR_LARGE_MODULE_SIDE)
                .max(QR_LARGE_MIN_SIDE)
        });
    desired
        .min(
            (OVERLAY_MARGIN + OVERLAY_PADDING)
                .mul_add(-2., f32::from(window.viewport_size().width)),
        )
        .min(f32::from(window.viewport_size().height) - QR_DIALOG_CHROME_HEIGHT)
}

impl Desktop {
    pub(crate) fn share_detail(
        &self,
        theme: Theme,
        id: usize,
        window: &Window,
        cx: &Context<Self>,
    ) -> Div {
        let Some(share) = self.shares.iter().find(|share| share.id == id) else {
            return column();
        };
        if share.has_link_stage() {
            self.active_share_detail(theme, share, window, cx)
        } else {
            self.settled_share_detail(theme, share, cx)
        }
    }

    fn active_share_detail(
        &self,
        theme: Theme,
        share: &Share,
        window: &Window,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        let id = share.id;
        let publication = share.live_publication();
        let link = publication.map(|pub_| pub_.primary(self.browser_trace));
        let traced = publication.is_some_and(|pub_| pub_.is_traced(self.browser_trace));
        // No run arrives in a dialog: its slot raises a whirl of its own while
        // the link is pending and opens the moment the link exists.
        let slot = QrSlot::new(
            ("detail-qr", id),
            link.and_then(|link| link.qr().ok()).cloned(),
            matches!(share.state, ShareState::Preparing { .. }),
            locale.text(Text::QrUnavailable),
        )
        .still(cx.reduce_motion());
        let information = column()
            .flex_1()
            .min_w_0()
            .gap(px(24.))
            .child(share_summary(theme, share, share.tone, locale))
            .child(
                row()
                    .justify_between()
                    .flex_wrap()
                    .gap(px(8.))
                    .child(theme.caption(locale.created(&share.age.description(locale))))
                    .child(
                        row()
                            .gap(px(8.))
                            .when(traced, |el| {
                                el.child(
                                    theme.badge(locale.text(Text::BrowserTrace), Tone::Lavender),
                                )
                            })
                            .child(theme.badge(locale.text(share.status().0), share.status().1)),
                    ),
            )
            .children(status_notice(theme, share, locale))
            .child(
                column()
                    .gap(px(8.))
                    .child(self.share_copy_button(id, publication, cx))
                    .child(self.share_link_disclosure(theme, id, publication, cx)),
            );
        let (control_text, control_icon, control_action) = share.control();
        column()
            .gap(px(24.))
            .child(
                div()
                    .flex()
                    .items_center()
                    .gap(px(LINK_COLUMN_GAP))
                    .when(
                        !link_columns_fit(detail_width(Some(share), window), OVERLAY_PADDING),
                        |el| el.flex_col().items_stretch(),
                    )
                    .child(information)
                    .child(
                        column()
                            .items_center()
                            .child(Self::share_qr(theme, id, slot, traced, cx)),
                    ),
            )
            .child(
                row()
                    .justify_between()
                    .flex_wrap()
                    .gap(px(8.))
                    .pt(px(16.))
                    .border_t_1()
                    .border_color(theme.border())
                    .child(
                        row()
                            .gap(px(7.))
                            .opacity(if share.live() { 1. } else { 0. })
                            .child(icon(Icon::Monitor, 16.).text_color(theme.muted_text()))
                            .child(theme.caption(locale.text(Text::KeepOpenToReceive))),
                    )
                    .child(
                        Self::button(
                            "detail-toggle",
                            locale.text(control_text),
                            control_icon,
                            ButtonStyle::Quiet,
                            control_action,
                            cx,
                        )
                        .compact(),
                    ),
            )
            .children(omission_details(theme, share, locale))
    }

    fn settled_share_detail(&self, theme: Theme, share: &Share, cx: &Context<Self>) -> Div {
        let locale = language(cx);
        let choices = match share.state {
            ShareState::AwaitingAuthorization(windshare_host::ShareAuthorization::Official) => {
                self.account_view(cx).and_then(|view| {
                    Self::share_account_choices(
                        view,
                        crate::account::ShareAccountEntries::for_view(view),
                        cx,
                    )
                })
            }
            _ => None,
        };
        let (status_text, status_tone) = share.status();
        let (control_text, control_icon, control_action) = share.control();
        let tile_tone = share.visual_tone();
        let control_style = if matches!(control_action, Action::StopShare(_)) {
            ButtonStyle::Quiet
        } else {
            ButtonStyle::Primary
        };
        column()
            .gap(px(22.))
            .child(share_summary(theme, share, tile_tone, locale))
            .child(
                row()
                    .justify_between()
                    .flex_wrap()
                    .gap(px(8.))
                    .child(theme.caption(locale.created(&share.age.description(locale))))
                    .child(theme.badge(locale.text(status_text), status_tone)),
            )
            .children(status_notice(theme, share, locale))
            .child(
                row()
                    .justify_end()
                    .flex_wrap()
                    .gap(px(8.))
                    .pt(px(16.))
                    .border_t_1()
                    .border_color(theme.border())
                    .when(choices.is_none(), |row| {
                        row.child(Self::button(
                            "detail-toggle",
                            locale.text(control_text),
                            control_icon,
                            control_style,
                            control_action,
                            cx,
                        ))
                    })
                    .children(choices),
            )
            .children(omission_details(theme, share, locale))
    }

    pub(crate) fn share_qr_detail(
        &self,
        theme: Theme,
        id: usize,
        window: &Window,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        let Some(share) = self.shares.iter().find(|share| share.id == id) else {
            return column();
        };
        column()
            .items_center()
            .gap(px(18.))
            .child(
                theme
                    .label(share.display_name(), 17.)
                    .w_full()
                    .line_clamp(2)
                    .text_center(),
            )
            .child(
                share
                    .usable_link(self.browser_trace)
                    .and_then(|link| link.qr().ok())
                    .map_or_else(
                        || column().child(theme.caption(locale.text(Text::QrUnavailable))),
                        |code| {
                            column().child(
                                code.view()
                                    .size(px(enlarged_qr_side(share, self.browser_trace, window)))
                                    .flex_shrink_0(),
                            )
                        },
                    ),
            )
            .child(
                row()
                    .gap(px(7.))
                    .child(icon(Icon::Monitor, 16.).text_color(theme.muted_text()))
                    .child(theme.caption(locale.text(Text::KeepOpenToReceive))),
            )
    }
}

fn share_summary(theme: Theme, share: &Share, tone: Tone, locale: Language) -> Div {
    row()
        .gap(px(14.))
        .child(theme.icon_tile(share.symbol, tone, 48.))
        .child(
            column()
                .flex_1()
                .min_w_0()
                .gap(px(7.))
                .child(theme.heading(share.display_name(), 22.).line_clamp(2))
                .child(theme.caption(share.description(locale))),
        )
}
