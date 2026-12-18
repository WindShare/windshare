mod conflict_pages;
mod file_recovery;
mod row;
mod state;
mod summary;

pub use state::{
    ActiveReceiveSummary, TransferCounts, TransferDetailsExpansion, TransferFilter,
    TransferSection, discard_action_tooltip, should_promote_retry_cleanup,
    summarize_active_receives, transfer_status_presentation,
};

use crate::{
    desktop::Desktop,
    layout::{FlowLayout, MAX_PAGE_WIDTH, page_gutter},
    live::Runtime,
    localization::{Language, Text, language},
    model::{Action, Page},
    motion::{SpiritMood, scaled_spirit},
};
use gpui::{Animation, AnimationExt, Div, FontWeight, Window, ease_out_quint, prelude::*, px};
use state::{partition_preview_transfers, partition_receives};
use std::time::Duration;
use windshare_host::ReceiveTransfer;
use windshare_ui::{Button, ButtonStyle, COMPACT_WIDTH, Icon, Theme, Tone, column, row};

#[derive(Clone, Copy)]
struct NativeSectionLayout {
    compact: bool,
    show_header: bool,
    show_clear: bool,
    dot_tone: Tone,
}

impl Desktop {
    pub fn transfers_workspace_page(&self, window: &Window, cx: &Context<Self>) -> Div {
        let theme = Theme::current(window, cx);
        let compact = window.viewport_size().width < px(COMPACT_WIDTH);
        let layout = FlowLayout::for_window(window);
        let gutter = px(page_gutter(compact));

        let is_empty = match &self.runtime {
            Runtime::Native(session) => session.model(cx).receives.is_empty(),
            Runtime::Preview(_) => self.transfers.is_empty(),
        };
        if is_empty {
            return self.transfers_empty_workspace(theme, layout, gutter, cx);
        }

        let counts = match &self.runtime {
            Runtime::Native(session) => TransferCounts::from_receives(&session.model(cx).receives),
            Runtime::Preview(_) => TransferCounts::from_preview(&self.transfers),
        };
        let active_filter = counts.effective_filter(self.transfer_filter);

        column()
            .flex_1()
            .min_h_0()
            .child(Self::transfers_header(
                theme,
                compact,
                gutter,
                counts,
                active_filter,
                cx,
            ))
            .child(
                column()
                    .id(("transfers-scroll", active_filter as usize))
                    .overflow_y_scroll()
                    .items_center()
                    .flex_1()
                    .min_h_0()
                    .px(gutter)
                    .pt(px(4.))
                    .pb(px(28.))
                    .child(
                        column()
                            .w_full()
                            .max_w(px(MAX_PAGE_WIDTH))
                            .flex_shrink_0()
                            .gap(px(18.))
                            .children(self.workspace_notices(
                                theme,
                                self.workspace_rendered_config_failure(cx),
                                cx,
                            ))
                            .child(self.transfers_body(theme, compact, counts, active_filter, cx)),
                    ),
            )
    }

    fn transfers_empty_workspace(
        &self,
        theme: Theme,
        layout: FlowLayout,
        gutter: gpui::Pixels,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        let notices = self.workspace_notices(theme, self.workspace_rendered_config_failure(cx), cx);
        let empty = column()
            .w_full()
            .items_center()
            .gap(px(18.))
            .child(scaled_spirit(
                "empty-transfers-spirit",
                SpiritMood::Idle,
                Tone::Lavender,
                layout.scene_scale(),
                cx.reduce_motion(),
            ))
            .child(theme.heading(locale.text(Text::NoTransfers), 24.))
            .child(
                Self::button(
                    "empty-receive-action",
                    locale.text(Text::ReceiveFilesAction),
                    Icon::Download,
                    ButtonStyle::Tinted(Tone::Lavender),
                    Action::Receive,
                    cx,
                )
                .large(),
            )
            .with_animation(
                ("page-enter", Page::Transfers as usize),
                Animation::new(Duration::from_millis(if cx.reduce_motion() {
                    1
                } else {
                    260
                }))
                .with_easing(ease_out_quint()),
                gpui::Styled::opacity,
            );

        column().flex_1().min_h_0().child(
            column()
                .id(("page-scroll", Page::Transfers as usize))
                .overflow_y_scroll()
                .items_center()
                .flex_1()
                .min_h_0()
                .px(gutter)
                .pt(px(layout.page_top()))
                .pb(px(32.))
                .child(
                    column()
                        .w_full()
                        .max_w(px(MAX_PAGE_WIDTH))
                        .flex_1()
                        .justify_center()
                        .gap(px(20.))
                        .children(notices)
                        .child(empty),
                ),
        )
    }

    fn transfers_header(
        theme: Theme,
        compact: bool,
        gutter: gpui::Pixels,
        counts: TransferCounts,
        active_filter: TransferFilter,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        column()
            .items_center()
            .flex_shrink_0()
            .px(gutter)
            .pt(px(if compact { 16. } else { 22. }))
            .pb(px(16.))
            .child(
                row()
                    .w_full()
                    .max_w(px(MAX_PAGE_WIDTH))
                    .flex_wrap()
                    .justify_between()
                    .gap(px(16.))
                    .child(theme.heading(
                        Page::Transfers.title(locale),
                        if compact { 26. } else { 30. },
                    ))
                    .when(counts.show_filters(), |el| {
                        el.child(Self::transfers_filter_tabs(
                            theme,
                            counts,
                            active_filter,
                            cx,
                        ))
                    }),
            )
    }

    fn transfers_filter_tabs(
        theme: Theme,
        counts: TransferCounts,
        active: TransferFilter,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        row()
            .flex_wrap()
            .gap(px(4.))
            .p(px(4.))
            .rounded(px(12.))
            .bg(theme.inset())
            .children(TransferFilter::ALL.into_iter().map(|filter| {
                let count = counts.count_for(filter);
                let label = Language::transfer_filter_label(locale.text(filter.label()), count);
                let selected = filter == active;
                Button::new(("rx-filter", filter as usize), label)
                    .style(if selected {
                        ButtonStyle::Secondary
                    } else {
                        ButtonStyle::Ghost
                    })
                    .compact()
                    .on_press(cx.listener(move |this, (), window, cx| {
                        this.dispatch(Action::TransferFilter(filter), window, cx);
                    }))
            }))
    }

    fn transfers_body(
        &self,
        theme: Theme,
        compact: bool,
        counts: TransferCounts,
        active_filter: TransferFilter,
        cx: &Context<Self>,
    ) -> Div {
        if self.runtime.is_preview() {
            return self.preview_transfers_body(theme, compact, active_filter, cx);
        }
        let Runtime::Native(session) = &self.runtime else {
            return column();
        };
        let receives = &session.model(cx).receives;
        let sections = partition_receives(receives, active_filter);
        if sections.is_empty() {
            return Self::empty_filtered_transfers(theme, cx);
        }
        let show_all_headers = sections.len() > 1;
        let can_clear = counts.clearable_completed > 0;
        let mut row_index = 0usize;
        column()
            .gap(px(20.))
            .children(sections.into_iter().map(|(section, items)| {
                let start = row_index;
                row_index += items.len();
                let show_clear = section == TransferSection::Completed && can_clear;
                let show_header = show_all_headers || show_clear;
                let dot_tone = if section == TransferSection::Pending
                    && items.iter().any(|item| item.needs_attention())
                {
                    Tone::Rose
                } else {
                    section.dot_tone()
                };
                self.native_section_block(
                    theme,
                    section,
                    &items,
                    start,
                    NativeSectionLayout {
                        compact,
                        show_header,
                        show_clear,
                        dot_tone,
                    },
                    cx,
                )
            }))
    }

    fn native_section_block(
        &self,
        theme: Theme,
        section: TransferSection,
        items: &[&ReceiveTransfer],
        start_index: usize,
        layout: NativeSectionLayout,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        let card =
            theme
                .card()
                .rounded(px(18.))
                .overflow_hidden()
                .children(items.iter().enumerate().map(|(offset, transfer)| {
                    let row_view = self.native_transfer_row(
                        theme,
                        start_index + offset,
                        transfer,
                        layout.compact,
                        cx,
                    );
                    column()
                        .when(offset > 0, |col| col.child(theme.separator()))
                        .child(row_view)
                }));

        column()
            .gap(px(10.))
            .when(layout.show_header, |col| {
                col.child(
                    row()
                        .justify_between()
                        .gap(px(12.))
                        .px(px(4.))
                        .child(
                            row().gap(px(8.)).child(theme.dot(layout.dot_tone)).child(
                                theme
                                    .label(
                                        Language::transfer_section_heading(
                                            locale.text(section.title()),
                                            items.len(),
                                        ),
                                        13.,
                                    )
                                    .font_weight(FontWeight::SEMIBOLD)
                                    .text_color(theme.muted_text()),
                            ),
                        )
                        .when(layout.show_clear, |el| {
                            el.child(
                                Self::button(
                                    "clear-completed-transfers",
                                    locale.text(Text::ClearCompleted),
                                    Icon::Trash,
                                    ButtonStyle::Quiet,
                                    Action::ClearCompletedTransfers,
                                    cx,
                                )
                                .compact(),
                            )
                        }),
                )
            })
            .child(card)
    }

    fn preview_transfers_body(
        &self,
        theme: Theme,
        compact: bool,
        active_filter: TransferFilter,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        let sections = partition_preview_transfers(&self.transfers, active_filter);
        if sections.is_empty() {
            return Self::empty_filtered_transfers(theme, cx);
        }
        let show_headers = sections.len() > 1;
        column()
            .gap(px(20.))
            .children(sections.into_iter().map(|(section, items)| {
                let card = theme.card().rounded(px(18.)).overflow_hidden().children(
                    items.iter().enumerate().map(|(offset, (idx, transfer))| {
                        column()
                            .when(offset > 0, |col| col.child(theme.separator()))
                            .child(self.preview_transfer_row(theme, *idx, transfer, compact, cx))
                    }),
                );
                column()
                    .gap(px(10.))
                    .when(show_headers, |col| {
                        col.child(
                            row()
                                .gap(px(8.))
                                .px(px(4.))
                                .child(theme.dot(section.dot_tone()))
                                .child(
                                    theme
                                        .label(
                                            Language::transfer_section_heading(
                                                locale.text(section.title()),
                                                items.len(),
                                            ),
                                            13.,
                                        )
                                        .font_weight(FontWeight::SEMIBOLD)
                                        .text_color(theme.muted_text()),
                                ),
                        )
                    })
                    .child(card)
            }))
    }

    fn empty_filtered_transfers(theme: Theme, cx: &Context<Self>) -> Div {
        let locale = language(cx);
        theme
            .card()
            .rounded(px(18.))
            .p(px(36.))
            .items_center()
            .gap(px(12.))
            .child(theme.caption(locale.text(Text::NoMatchingTransfers)))
            .child(
                Button::new("rx-show-all", locale.text(Text::ShowAllTransfers))
                    .style(ButtonStyle::Secondary)
                    .compact()
                    .on_press(cx.listener(|this, (), window, cx| {
                        this.dispatch(Action::TransferFilter(TransferFilter::All), window, cx);
                    })),
            )
    }

    pub fn active_receive_summary(&self, cx: &gpui::App) -> Option<ActiveReceiveSummary> {
        let Runtime::Native(session) = &self.runtime else {
            return None;
        };
        summarize_active_receives(&session.model(cx).receives)
    }
}
