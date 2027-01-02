use super::{
    link_views::{CopySurface, LINK_PANEL_WIDTH, link_columns, share_summary},
    notice::{omission_details, status_notice},
    qr_slot::QrSlot,
    status::share_status,
};
use crate::{
    desktop::Desktop,
    localization::{Language, Text, language},
    model::{Action, Share, ShareState},
    overlays::{OVERLAY_MARGIN, OVERLAY_PADDING},
};
use gpui::{Div, Window, prelude::*, px};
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
    pub(crate) fn share_detail(&self, theme: Theme, id: usize, cx: &Context<Self>) -> Div {
        let Some(share) = self.shares.iter().find(|share| share.id == id) else {
            return column();
        };
        if share.has_link_stage() {
            self.active_share_detail(theme, share, cx)
        } else {
            self.settled_share_detail(theme, share, cx)
        }
    }

    fn active_share_detail(&self, theme: Theme, share: &Share, cx: &Context<Self>) -> Div {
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
                            .child(share_status(theme, share, locale)),
                    ),
            )
            .children(status_notice(theme, share, locale))
            .child(
                column()
                    .gap(px(8.))
                    .child(self.share_copy_button(id, CopySurface::Panel(publication), cx))
                    .when(publication.is_some(), |el| {
                        el.child(self.share_link_disclosure(id, cx))
                    }),
            );
        column()
            .gap(px(24.))
            .child(link_columns(
                information,
                Self::share_qr(theme, id, slot, traced, cx),
            ))
            .children(self.expanded_link(theme, id, publication, cx))
            .children(self.expanded_pickup(id, cx))
            .child(
                row()
                    .justify_between()
                    .flex_wrap()
                    .gap(px(8.))
                    .pt(px(16.))
                    .border_t_1()
                    .border_color(theme.border())
                    .child(column().gap(px(4.)).when(share.live(), |el| {
                        el.child(keep_running(theme, locale))
                            .children(self.idle_policy(theme, share, cx))
                    }))
                    .child(Self::share_control(share, cx)),
            )
            .children(omission_details(theme, share, locale))
    }

    fn settled_share_detail(&self, theme: Theme, share: &Share, cx: &Context<Self>) -> Div {
        let locale = language(cx);
        let detail = column()
            .gap(px(22.))
            .child(share_summary(theme, share, share.visual_tone(), locale))
            .child(
                row()
                    .justify_between()
                    .flex_wrap()
                    .gap(px(8.))
                    .child(theme.caption(locale.created(&share.age.description(locale))))
                    .child(share_status(theme, share, locale)),
            );
        if let ShareState::AwaitingNetwork { blocking, .. } = share.state {
            let recovery = if let Some((setup, context)) = self.share_setup_blocker(share, cx) {
                self.setup_return_for_context(theme, setup, context, cx)
            } else {
                self.share_recovery(theme, share, blocking, cx)
            };
            return detail
                .child(recovery)
                .children(omission_details(theme, share, locale));
        }
        let (control_text, control_icon, control_action) = share.control();
        let control_style = if matches!(control_action, Action::StopShare(_)) {
            ButtonStyle::Quiet
        } else {
            ButtonStyle::Primary
        };
        detail
            .children(status_notice(theme, share, locale))
            .child(
                row()
                    .justify_end()
                    .flex_wrap()
                    .gap(px(8.))
                    .pt(px(16.))
                    .border_t_1()
                    .border_color(theme.border())
                    .child(Self::button(
                        "detail-toggle",
                        locale.text(control_text),
                        control_icon,
                        control_style,
                        control_action,
                        cx,
                    )),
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
            .child(keep_running(theme, locale))
    }
}

fn keep_running(theme: Theme, locale: Language) -> Div {
    row()
        .gap(px(7.))
        .child(icon(Icon::Monitor, 16.).text_color(theme.muted_text()))
        .child(theme.caption(locale.text(Text::KeepOpenToReceive)))
}
