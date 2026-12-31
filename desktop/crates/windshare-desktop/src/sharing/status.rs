use crate::{
    localization::Language,
    model::{Share, ShareState},
};
use gpui::{Div, FontWeight, div, prelude::*, px};
use windshare_ui::{Icon, Theme, UI_FONT, icon, row};

const MARK_SIZE: f32 = 8.;
const SYMBOL_SIZE: f32 = 15.;

pub(super) fn share_status(theme: Theme, share: &Share, locale: Language) -> Div {
    let (label, tone) = share.status();
    let (background, foreground) = if share.live() {
        (theme.live_accent(), theme.canvas())
    } else {
        (tone.surface(theme), tone.text(theme))
    };
    // The shape must still distinguish serving from stopped without colour.
    let mark = match share.state {
        ShareState::Live { .. } => div()
            .size(px(MARK_SIZE))
            .flex_shrink_0()
            .rounded_full()
            .bg(foreground)
            .into_any_element(),
        ShareState::Stopping { .. } | ShareState::Stopped { .. } | ShareState::Cancelled { .. } => {
            div()
                .size(px(MARK_SIZE))
                .flex_shrink_0()
                .rounded(px(2.))
                .bg(foreground)
                .into_any_element()
        }
        ShareState::Preparing { .. }
        | ShareState::AwaitingAuthorization {
            relay_alternatives: Some(_),
            ..
        } => icon(Icon::Clock, SYMBOL_SIZE)
            .text_color(foreground)
            .into_any_element(),
        ShareState::AwaitingAuthorization { .. }
        | ShareState::AwaitingConfiguration { .. }
        | ShareState::AwaitingNetwork { .. }
        | ShareState::Failed { .. } => icon(Icon::Alert, SYMBOL_SIZE)
            .text_color(foreground)
            .into_any_element(),
    };
    row()
        .max_w_full()
        .gap(px(6.))
        .px(px(9.))
        .py(px(4.))
        .rounded_full()
        .bg(background)
        .text_color(foreground)
        .font_family(UI_FONT)
        .font_weight(FontWeight::MEDIUM)
        .text_size(px(13.))
        .line_height(px(20.))
        .child(mark)
        .child(div().min_w_0().child(locale.text(label)))
}
