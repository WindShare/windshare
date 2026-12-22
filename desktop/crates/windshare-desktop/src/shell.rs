use crate::localization::{Text, language};
use crate::{
    artwork::Artwork,
    desktop::Desktop,
    model::{Action, Page},
};
use gpui::{App, Div, Role, Window, div, point, prelude::*, px};
use windshare_ui::{
    Button, ButtonStyle, FONT, Icon, SIDEBAR_COMPACT_WIDTH, SIDEBAR_WIDTH, Theme, Tone, column,
    row, tabular_figures, toggle_window_maximize, window_drag_area,
};

use crate::layout::{STATUSBAR_HEIGHT, TITLEBAR_HEIGHT};
const BRAND_MARK_SIZE: f32 = 42.;
const COMPACT_BRAND_MARK_SIZE: f32 = 36.;

impl Desktop {
    fn titlebar_drag_area() -> Div {
        window_drag_area().h(px(TITLEBAR_HEIGHT)).flex_shrink_0()
    }

    pub fn titlebar(window: &Window, cx: &Context<Self>) -> Div {
        let locale = language(cx);
        let (maximize_icon, maximize_label) = if window.is_maximized() {
            (Icon::Restore, Text::RestoreWindow)
        } else {
            (Icon::Maximize, Text::Maximize)
        };
        row()
            .h(px(TITLEBAR_HEIGHT))
            .flex_shrink_0()
            .pl(px(16.))
            .pr(px(5.))
            .child(Self::titlebar_drag_area().flex_1())
            .when(cfg!(not(target_os = "macos")), |el| {
                el.child(
                    row()
                        .gap_1()
                        .child(
                            Button::new("minimize", "")
                                .icon(Icon::Minimize)
                                .compact()
                                .style(ButtonStyle::Ghost)
                                .tooltip(locale.text(Text::Minimize))
                                .on_press(|(), window, _| window.minimize_window()),
                        )
                        .child(
                            Button::new("maximize", "")
                                .icon(maximize_icon)
                                .compact()
                                .style(ButtonStyle::Ghost)
                                .tooltip(locale.text(maximize_label))
                                .on_press(|(), window, _| toggle_window_maximize(window)),
                        )
                        .child(
                            Button::new("close-window", "")
                                .icon(Icon::Close)
                                .compact()
                                .style(ButtonStyle::Ghost)
                                .tooltip(locale.text(Text::CloseWindow))
                                .on_press(cx.listener(|this, (), window, cx| {
                                    this.request_quit(window, cx);
                                })),
                        ),
                )
            })
    }

    pub fn sidebar(&self, theme: Theme, compact: bool, cx: &Context<Self>) -> Div {
        column()
            .w(px(if compact {
                SIDEBAR_COMPACT_WIDTH
            } else {
                SIDEBAR_WIDTH
            }))
            .h_full()
            .flex_shrink_0()
            .when(self.page != Page::SuperShare, |el| {
                el.bg(theme.sidebar())
                    .border_r_1()
                    .border_color(theme.border())
            })
            .child(Self::titlebar_drag_area().w_full())
            .child(self.sidebar_content(theme, compact, cx))
    }

    fn sidebar_content(&self, theme: Theme, compact: bool, cx: &Context<Self>) -> Div {
        let mark_size = if compact {
            COMPACT_BRAND_MARK_SIZE
        } else {
            BRAND_MARK_SIZE
        };
        let mark =
            if self.super_share.read(cx).enabled() {
                crate::supershare::brand_mark(mark_size)
            } else {
                div().relative().size(px(mark_size)).flex_shrink_0().child(
                    Artwork::BrandMark.sprite(point(mark_size / 2., mark_size / 2.), mark_size),
                )
            };
        // SuperShare is intentionally hidden behind the logo artwork alone.
        // Keep the wordmark inert and omit hover/cursor hints: these are deliberate
        // interaction choices, not missing UI states to improve. Keyboard focus remains visible.
        let logo_entry = mark
            .id("logo-super")
            .role(Role::Button)
            .aria_label("SuperShare")
            .rounded(px(8.))
            .focusable()
            .tab_index(0)
            .focus_visible(|style| style.bg(theme.navigation_hover()))
            .on_click(cx.listener(|this, _, window, cx| {
                cx.stop_propagation();
                this.dispatch(Action::Navigate(Page::SuperShare), window, cx);
            }));
        column()
            .flex_1()
            .min_h_0()
            .px(px(if compact { 13. } else { 18. }))
            .pt(px(22.))
            .pb(px(22.))
            .child(
                row().gap(px(8.)).mb(px(42.)).child(logo_entry).child(
                    theme
                        .heading("WindShare", if compact { 18. } else { 22. })
                        .font_family(FONT)
                        .text_color(theme.accent_text()),
                ),
            )
            .child(
                column()
                    .gap(px(10.))
                    .child(self.navigation(Page::Share, Icon::Upload, cx))
                    .child(self.navigation(Page::Receive, Icon::Download, cx)),
            )
            .child(div().my(px(25.)).child(theme.separator()))
            .child(
                column()
                    .gap(px(8.))
                    .child(self.navigation(Page::Shares, Icon::Folder, cx))
                    .child(self.transfers_navigation(theme, cx)),
            )
            .child(div().flex_1().min_h(px(40.)))
            .child(self.navigation(Page::Settings, Icon::Settings, cx))
            .child(self.about_navigation(theme, compact, cx))
    }

    fn about_navigation(&self, theme: Theme, compact: bool, cx: &Context<Self>) -> Div {
        let locale = language(cx);
        let available = self.updates.available();
        let label = if compact || available.is_some() {
            Text::AboutShort
        } else {
            Text::About
        };
        div()
            .relative()
            .w_full()
            .child(
                Self::button(
                    "about-nav",
                    locale.text(label),
                    Icon::Help,
                    ButtonStyle::Navigation,
                    Action::About,
                    cx,
                )
                .full_width()
                .align_start()
                .when_some(available, |button, version| {
                    button.tooltip(locale.update_available(version))
                }),
            )
            .when(available.is_some(), |el| {
                el.child(
                    row()
                        .absolute()
                        .right(px(12.))
                        .top_0()
                        .bottom_0()
                        .child(theme.badge(locale.text(Text::UpdateBadge), Tone::Mint)),
                )
            })
    }

    fn transfers_navigation(&self, theme: Theme, cx: &Context<Self>) -> Div {
        let badge = self.transfers_sidebar_badge(cx);
        div()
            .relative()
            .w_full()
            .child(self.navigation(Page::Transfers, Icon::Activity, cx))
            .when_some(badge, |el, (count, tone)| {
                el.child(
                    div()
                        .absolute()
                        .right(px(12.))
                        .top_0()
                        .bottom_0()
                        .flex()
                        .items_center()
                        .child(theme.badge(count.to_string(), tone)),
                )
            })
    }

    fn transfers_sidebar_badge(&self, cx: &App) -> Option<(usize, Tone)> {
        let crate::live::Runtime::Native(session) = &self.runtime else {
            return None;
        };
        let receives = &session.model(cx).receives;
        let active = receives.iter().filter(|item| item.is_active()).count();
        if active > 0 {
            return Some((active, Tone::Lavender));
        }
        let attention = receives
            .iter()
            .filter(|item| item.needs_attention())
            .count();
        if attention > 0 {
            return Some((attention, Tone::Rose));
        }
        let retained_paused = receives
            .iter()
            .filter(|item| item.retained && item.continuation.needs_reopen())
            .count();
        (retained_paused > 0).then_some((retained_paused, Tone::Neutral))
    }

    fn navigation(&self, page: Page, symbol: Icon, cx: &Context<Self>) -> Button {
        let locale = language(cx);
        Self::button(
            ("nav", page as usize),
            page.title(locale),
            symbol,
            if self.page == page {
                ButtonStyle::ActiveNavigation(if page == Page::Receive {
                    Tone::Lavender
                } else {
                    Tone::Mint
                })
            } else {
                ButtonStyle::Navigation
            },
            Action::Navigate(page),
            cx,
        )
        .full_width()
        .align_start()
        .large()
        .disabled(!self.page_available(page))
    }

    pub fn page_heading(&self, theme: Theme, compact: bool, cx: &Context<Self>) -> Div {
        let locale = language(cx);
        row()
            .justify_between()
            .gap(px(20.))
            .child(
                column()
                    .flex_1()
                    .min_w_0()
                    .gap(px(10.))
                    .child(theme.heading(self.page.title(locale), if compact { 30. } else { 34. }))
                    .child(
                        theme
                            .label(self.page.subtitle(locale), 16.)
                            .text_color(theme.muted_text())
                            .line_height(px(26.)),
                    ),
            )
            .when(self.page == Page::Shares, |el| {
                el.child(
                    Self::button(
                        "new-share-top",
                        locale.text(Text::NewShare),
                        Icon::Plus,
                        ButtonStyle::Primary,
                        Action::NewShare,
                        cx,
                    )
                    .tooltip(locale.text(Text::NewShareShortcut)),
                )
            })
    }

    pub fn statusbar(&self, theme: Theme, cx: &Context<Self>) -> Div {
        let locale = language(cx);
        // Suppress the global statusbar readout while a sub-second download is within
        // its grace window, or when the single active transfer is already front-and-center
        // in the Receive workspace right above the statusbar.
        let active_receives = self
            .receive_ui
            .statusbar_receive_visible()
            .then(|| self.active_receive_summary(cx))
            .flatten()
            .filter(|summary| !(self.page == Page::Receive && summary.count == 1));
        row()
            .h(px(STATUSBAR_HEIGHT))
            .flex_shrink_0()
            .justify_between()
            .px(px(28.))
            .gap(px(12.))
            .child(
                row()
                    .gap(px(8.))
                    .child(theme.dot(if self.runtime.is_preview() {
                        Tone::Peach
                    } else {
                        Tone::Mint
                    }))
                    .child(
                        theme
                            .label(locale.text(self.runtime.status(cx)), 12.)
                            .text_color(theme.muted_text()),
                    ),
            )
            .when_some(active_receives, |el, summary| {
                let label = locale.receiving_statusbar(summary.count, summary.bytes_per_second);
                el.child(
                    row()
                        .id("statusbar-active-receives")
                        .role(Role::Button)
                        .aria_label(label.clone())
                        .gap(px(6.))
                        .px(px(10.))
                        .py(px(4.))
                        .rounded(px(8.))
                        .cursor_pointer()
                        .hover(move |s| s.bg(theme.inset()))
                        .on_click(cx.listener(|this, _, window, cx| {
                            this.dispatch(Action::Navigate(Page::Transfers), window, cx);
                        }))
                        .child(theme.dot(Tone::Lavender))
                        .child(
                            theme
                                .label(label, 12.)
                                .font_features(tabular_figures())
                                .text_color(Tone::Lavender.text(theme)),
                        ),
                )
            })
    }
}
