use super::{
    link_views::{CopySurface, share_title},
    status::share_status,
};
use crate::{
    desktop::Desktop,
    localization::{Language, Text, language},
    model::{Action, Filter, Share},
};
use gpui::{Div, Stateful, Window, div, prelude::*, px};
use windshare_ui::{
    Button, ButtonStyle, COMPACT_BUTTON_HEIGHT, Icon, RADIUS, StatefulHover, Theme, Tone, column,
    row,
};

const CARD_GAP: f32 = 18.;
const ENTRY_PADDING: f32 = 18.;
const ENTRY_GAP: f32 = 12.;
const ACTION_COLUMN_WIDTH: f32 = 240.;
const ROW_RADIUS: f32 = RADIUS - 1.;
const LIVE_TILE_OPACITY: f32 = 0.13;
const LIVE_DIVIDER_OPACITY: f32 = 0.5;

fn share_tile(theme: Theme, share: &Share, size: f32) -> Div {
    let (_, tone) = share.status();
    theme
        .icon_tile(share.symbol, tone, size)
        .when(share.live(), |tile| {
            tile.bg(theme.live_accent().opacity(LIVE_TILE_OPACITY))
        })
}

fn share_info(theme: Theme, share: &Share, locale: Language) -> Div {
    column()
        .min_w_0()
        .gap(px(5.))
        .child(
            share_title(theme, share, 17.).when(share.finished(), |title| {
                title.text_color(theme.muted_text())
            }),
        )
        .child(theme.caption(share.description(locale)).truncate())
}

impl Desktop {
    fn share_details_button(id: usize, cx: &Context<Self>) -> Button {
        Self::button(
            ("share-details", id),
            "",
            Icon::Chevron,
            ButtonStyle::Ghost,
            Action::Detail(id),
            cx,
        )
        .compact()
        .tooltip(language(cx).text(Text::ShareDetails))
    }

    fn share_actions(&self, theme: Theme, share: &Share, cx: &Context<Self>) -> Div {
        let locale = language(cx);
        row()
            .min_h(px(COMPACT_BUTTON_HEIGHT))
            .justify_between()
            .flex_wrap()
            .gap(px(6.))
            .child(share_status(theme, share, locale))
            .when_some(share.live_publication(), |el, publication| {
                el.child(self.share_copy_button(share.id, CopySurface::Library(publication), cx))
            })
    }

    fn share_card(
        &self,
        theme: Theme,
        share: &Share,
        window: &Window,
        cx: &Context<Self>,
    ) -> Stateful<Div> {
        let locale = language(cx);
        let id = share.id;
        let (_, tone) = share.status();
        let live = share.live();
        theme
            .card()
            .id(("share-card", id))
            .min_w_0()
            .p(px(ENTRY_PADDING))
            .gap(px(ENTRY_GAP))
            .when(live, |el| {
                el.bg(theme.live_surface())
                    .border_color(theme.live_border())
            })
            .cursor_pointer()
            .hover_tracked(window, move |s| {
                s.border_color(if live {
                    theme.live_accent()
                } else {
                    tone.accent(theme)
                })
            })
            .on_click(cx.listener(move |this, _, window, cx| {
                this.dispatch(Action::Detail(id), window, cx);
            }))
            .child(
                row()
                    .justify_between()
                    .child(share_tile(theme, share, 44.))
                    .child(Self::share_details_button(id, cx)),
            )
            .child(share_info(theme, share, locale))
            .child(
                column()
                    .pt(px(10.))
                    .border_t_1()
                    .border_color(if live {
                        theme.live_border().opacity(LIVE_DIVIDER_OPACITY)
                    } else {
                        theme.border()
                    })
                    .child(self.share_actions(theme, share, cx)),
            )
    }
    fn visible_shares(&self, cx: &Context<Self>) -> Vec<&Share> {
        let query = self.search.read(cx).editing_text().to_lowercase();
        self.shares
            .iter()
            .filter(|share| {
                share.name.to_lowercase().contains(&query)
                    && match self.filter {
                        Filter::All => true,
                        Filter::Live => share.live(),
                        Filter::Finished => share.finished(),
                    }
            })
            .collect()
    }
    pub fn shares_page(
        &self,
        theme: Theme,
        compact: bool,
        window: &Window,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        let shares = self.visible_shares(cx);
        let count = shares.len();
        let columns = if compact { 2 } else { 3 };
        column()
            .gap(px(24.))
            .child(
                row()
                    .justify_between()
                    .flex_wrap()
                    .gap_4()
                    .child(self.share_filters(theme, cx))
                    .child(
                        row()
                            .gap_2()
                            .child(
                                div()
                                    .w(px(if compact { 175. } else { 220. }))
                                    .child(self.search.clone()),
                            )
                            .child(
                                Self::button(
                                    "layout",
                                    "",
                                    if self.grid { Icon::List } else { Icon::Grid },
                                    ButtonStyle::Secondary,
                                    Action::ToggleGrid,
                                    cx,
                                )
                                .tooltip(locale.text(Text::ChangeLayout)),
                            ),
                    ),
            )
            .child(
                row()
                    .justify_between()
                    .child(theme.caption(locale.shares(count)))
                    .child(theme.caption(locale.text(Text::NewestFirst))),
            )
            .when(count == 0, |el| el.child(Self::empty_shares(theme, cx)))
            .when(count > 0 && self.grid, |el| {
                el.child(
                    div().grid().grid_cols(columns).gap(px(CARD_GAP)).children(
                        shares
                            .iter()
                            .map(|share| self.share_card(theme, share, window, cx)),
                    ),
                )
            })
            .when(count > 0 && !self.grid, |el| {
                el.child(
                    theme
                        .card()
                        .children(shares.iter().enumerate().map(|(index, share)| {
                            // GPUI clips overflow to a rectangle, so the row paints its own outer corners.
                            self.share_list_row(theme, share, window, cx)
                                .when(index == 0, |row| {
                                    row.rounded_tl(px(ROW_RADIUS)).rounded_tr(px(ROW_RADIUS))
                                })
                                .when(index + 1 == count, |row| {
                                    row.rounded_bl(px(ROW_RADIUS)).rounded_br(px(ROW_RADIUS))
                                })
                                .when(index + 1 < count, gpui::Styled::border_b_1)
                        })),
                )
            })
    }
    fn share_filters(&self, theme: Theme, cx: &Context<Self>) -> Div {
        let locale = language(cx);
        row()
            .gap(px(4.))
            .p(px(4.))
            .rounded(px(11.))
            .bg(theme.inset())
            .children(
                [
                    (Filter::All, locale.text(Text::All)),
                    (Filter::Live, locale.text(Text::Sharing)),
                    (Filter::Finished, locale.text(Text::FinishedShares)),
                ]
                .into_iter()
                .map(|(filter, title)| {
                    Self::button(
                        ("filter", filter as usize),
                        title,
                        if filter == Filter::All {
                            Icon::Grid
                        } else if filter == Filter::Live {
                            Icon::Link
                        } else {
                            Icon::Close
                        },
                        if filter == self.filter {
                            ButtonStyle::Secondary
                        } else {
                            ButtonStyle::Ghost
                        },
                        Action::Filter(filter),
                        cx,
                    )
                    .compact()
                }),
            )
    }
    fn share_list_row(
        &self,
        theme: Theme,
        share: &Share,
        window: &Window,
        cx: &Context<Self>,
    ) -> Stateful<Div> {
        let id = share.id;
        let surface = if share.live() {
            theme.live_surface()
        } else {
            theme.surface()
        };
        row()
            .id(("share-row", id))
            .gap(px(ENTRY_GAP))
            .p(px(ENTRY_PADDING))
            .bg(surface)
            .border_color(theme.border())
            .cursor_pointer()
            .hover_tracked(window, move |s| s.bg(surface.blend(theme.ghost_hover())))
            .on_click(cx.listener(move |this, _, window, cx| {
                this.dispatch(Action::Detail(id), window, cx);
            }))
            .child(share_tile(theme, share, 40.))
            .child(share_info(theme, share, language(cx)).flex_1())
            .child(
                self.share_actions(theme, share, cx)
                    .w(px(ACTION_COLUMN_WIDTH))
                    .flex_shrink_0(),
            )
            .child(Self::share_details_button(id, cx))
    }
    fn empty_shares(theme: Theme, cx: &Context<Self>) -> Div {
        let locale = language(cx);
        theme
            .card()
            .h(px(330.))
            .items_center()
            .justify_center()
            .gap(px(12.))
            .child(theme.icon_tile(Icon::Search, Tone::Lavender, 58.))
            .child(theme.heading(locale.text(Text::NoSharesFound), 22.))
            .child(
                theme
                    .label(locale.text(Text::NoSharesFoundDetail), 16.)
                    .text_color(theme.muted_text()),
            )
            .child(Self::button(
                "empty-new",
                locale.text(Text::NewShare),
                Icon::Plus,
                ButtonStyle::Primary,
                Action::NewShare,
                cx,
            ))
    }
}
