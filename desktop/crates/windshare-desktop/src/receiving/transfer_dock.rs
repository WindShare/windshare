use super::state::{LONG_NAME_TOOLTIP_COLUMNS, display_width_columns, file_icon_for_name};
use crate::{
    desktop::Desktop,
    localization::{Language, Text, language},
    model::{Action, Page},
};
use gpui::{Div, FontWeight, prelude::*, px};
use windshare_host::{
    Model, ReceiveRecoveryIntent, ReceiveSession, ReceiveTransfer, ReceiveTransferKind,
    ReceiveTransferState,
};
use windshare_ui::{Button, ButtonStyle, FONT, Icon, Theme, Tone, column, row, text_tooltip};

#[cfg(test)]
#[path = "transfer_dock_tests.rs"]
mod tests;

pub(super) struct ShareTransferDock<'a> {
    pub primary: &'a ReceiveTransfer,
    pub extra_count: usize,
    pub represented_ops: Vec<&'a str>,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(super) enum CompletedScopeMatch {
    None,
    /// A completed transfer already covers the entire share while browsing a subfolder.
    WholeShare,
    /// A completed transfer matches the exact default footer scope (root share or current subfolder).
    ExactScope,
}

/// Classifies whether a visible completed transfer already covers the footer's default
/// download scope so the footer can yield primary visual emphasis to "Open folder".
pub(super) fn completed_scope_match(
    transfer: &ReceiveTransfer,
    scope_path: Option<&str>,
) -> CompletedScopeMatch {
    if transfer.state != ReceiveTransferState::Completed {
        return CompletedScopeMatch::None;
    }
    let whole_share =
        transfer.target_path.is_empty() && transfer.kind != ReceiveTransferKind::Selection;
    match scope_path {
        None if whole_share => CompletedScopeMatch::ExactScope,
        Some(path) if transfer.target_path == path => CompletedScopeMatch::ExactScope,
        Some(_) if whole_share => CompletedScopeMatch::WholeShare,
        _ => CompletedScopeMatch::None,
    }
}

const fn dock_priority(transfer: &ReceiveTransfer) -> u8 {
    if transfer.is_active() {
        0
    } else if matches!(
        transfer.state,
        ReceiveTransferState::Failed | ReceiveTransferState::Partial
    ) {
        1
    } else if matches!(transfer.state, ReceiveTransferState::Paused) {
        2
    } else {
        3
    }
}

pub(super) fn matching_resumable_transfers<'a>(
    model: &'a Model,
    session: &ReceiveSession,
    preferred_op_id: Option<&str>,
    is_excluded: impl Fn(&str) -> bool,
) -> Vec<&'a ReceiveTransfer> {
    if session.share_instance.is_empty() || !session.can_download() {
        return Vec::new();
    }
    let mut matched: Vec<&'a ReceiveTransfer> = model
        .receives
        .iter()
        .filter(|transfer| {
            !transfer.is_active()
                && transfer.can_resume
                && transfer.share_instance == session.share_instance
                && !is_excluded(&transfer.operation_id)
        })
        .collect();
    matched.sort_by(|left, right| {
        let left_pref = preferred_op_id == Some(left.operation_id.as_str());
        let right_pref = preferred_op_id == Some(right.operation_id.as_str());
        right_pref
            .cmp(&left_pref)
            .then_with(|| right.completed_bytes.cmp(&left.completed_bytes))
            .then_with(|| right.created_at_ms.cmp(&left.created_at_ms))
    });
    matched
}

pub(super) fn select_share_transfer_dock<'a>(
    model: &'a Model,
    session: &ReceiveSession,
    is_dismissed: impl Fn(&str) -> bool,
) -> Option<ShareTransferDock<'a>> {
    if session.share_instance.is_empty() {
        return None;
    }
    let mut matched: Vec<&'a ReceiveTransfer> = model
        .receives
        .iter()
        .filter(|transfer| {
            !transfer.retained
                && transfer.share_instance == session.share_instance
                && transfer.state != ReceiveTransferState::Cancelled
                && (transfer.is_active() || !is_dismissed(&transfer.operation_id))
        })
        .collect();
    if matched.is_empty() {
        return None;
    }
    // Preserve host newest-first ordering within each urgency tier so active and
    // failed transfers always surface above already-completed downloads.
    matched.sort_by_key(|transfer| dock_priority(transfer));
    let represented_ops = matched
        .iter()
        .map(|transfer| transfer.operation_id.as_str())
        .collect();
    Some(ShareTransferDock {
        primary: matched[0],
        extra_count: matched.len().saturating_sub(1),
        represented_ops,
    })
}

fn dock_icon_and_tone(transfer: &ReceiveTransfer) -> (Icon, Tone) {
    let symbol = match transfer.kind {
        ReceiveTransferKind::File => file_icon_for_name(&transfer.name).0,
        ReceiveTransferKind::Directory => Icon::Folder,
        ReceiveTransferKind::Selection => Icon::Download,
    };
    let tone = match transfer.state {
        ReceiveTransferState::Completed => Tone::Mint,
        ReceiveTransferState::Failed => Tone::Rose,
        ReceiveTransferState::Partial | ReceiveTransferState::Reconnecting => Tone::Peach,
        ReceiveTransferState::Paused | ReceiveTransferState::Cancelled => Tone::Neutral,
        _ => Tone::Lavender,
    };
    (symbol, tone)
}

impl Desktop {
    pub(super) fn explorer_transfer_dock(
        theme: Theme,
        dock: &ShareTransferDock<'_>,
        emphasize_open: bool,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        let transfer = dock.primary;
        let (symbol, tone) = dock_icon_and_tone(transfer);
        let display_name = if transfer.name.is_empty() {
            locale.text(Text::UnfinishedDownloadFallback).to_owned()
        } else {
            Language::safe_display_name(&transfer.name)
        };
        let fraction = transfer.progress_fraction();
        let percent = fraction.map(|ratio| format!("{:.0}%", (ratio * 100.0).trunc()));
        let show_indeterminate = fraction.is_none() && transfer.is_active();
        let metrics = Self::transfer_metrics_summary(transfer, locale);
        let error_caption = Self::transfer_error_caption(theme, transfer, locale);

        let card = column()
            .px(px(14.))
            .py(px(11.))
            .gap(px(8.))
            .rounded(px(14.))
            .bg(theme.inset())
            .border_1()
            .border_color(theme.border())
            .child(
                row()
                    .justify_between()
                    .gap(px(10.))
                    .child(
                        row()
                            .flex_1()
                            .min_w_0()
                            .gap(px(10.))
                            .child(theme.icon_tile(symbol, tone, 30.))
                            .child({
                                let long_name = display_width_columns(&display_name)
                                    > LONG_NAME_TOOLTIP_COLUMNS;
                                theme
                                    .label(display_name.clone(), 14.)
                                    .id("dock-transfer-name")
                                    .font_weight(FontWeight::SEMIBOLD)
                                    .flex_1()
                                    .min_w_0()
                                    .truncate()
                                    .when(long_name, |node| {
                                        node.tooltip(text_tooltip(display_name))
                                    })
                            }),
                    )
                    .child(
                        row()
                            .gap(px(6.))
                            .flex_shrink_0()
                            .when_some(percent, |el, pct| {
                                el.child(
                                    theme
                                        .label(pct, 13.)
                                        .font_family(FONT)
                                        .text_color(tone.text(theme)),
                                )
                            })
                            .child(Self::dock_transfer_actions(
                                transfer,
                                dock.extra_count,
                                emphasize_open,
                                cx,
                            )),
                    ),
            )
            .when_some(fraction, |col, ratio| {
                col.child(theme.progress(ratio, tone))
            })
            .when(show_indeterminate, |col| {
                col.child(theme.indeterminate_progress(tone, cx.reduce_motion()))
            })
            .child(
                row()
                    .justify_between()
                    .flex_wrap()
                    .gap(px(8.))
                    .child(Self::transfer_status_and_route(theme, transfer, locale))
                    .when(!metrics.is_empty(), |el| el.child(theme.caption(metrics))),
            )
            .when_some(error_caption, gpui::ParentElement::child);

        column()
            .flex_shrink_0()
            .border_t_1()
            .border_color(theme.border())
            .px(px(16.))
            .py(px(10.))
            .child(card)
    }

    fn dock_transfer_actions(
        transfer: &ReceiveTransfer,
        extra_count: usize,
        emphasize_open: bool,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        let op_id = transfer.operation_id.clone();
        let mut actions = row().gap(px(4.)).flex_shrink_0();

        if transfer.can_reveal_output() {
            let target = transfer.reveal_target().to_owned();
            let button = if transfer.state == ReceiveTransferState::Completed {
                let style = if emphasize_open {
                    ButtonStyle::Primary
                } else {
                    ButtonStyle::Secondary
                };
                Button::new("dock-open-folder", locale.text(Text::OpenFolder))
                    .icon(Icon::Folder)
                    .style(style)
                    .compact()
            } else {
                Button::new("dock-open-folder", "")
                    .icon(Icon::Folder)
                    .style(ButtonStyle::Ghost)
                    .compact()
                    .tooltip(locale.text(Text::OpenFolder))
            };
            actions = actions.child(button.on_press(cx.listener(move |this, (), _, cx| {
                this.reveal_received_path(&target, cx);
            })));
        }
        actions = Self::append_dock_pause_and_recovery(actions, transfer, cx);
        if transfer.can_discard {
            let discard_id = op_id.clone();
            let has_saved = transfer.has_saved_partial_data();
            let tip = if transfer.attention == "cleanup_pending" {
                Text::RetryCleanup
            } else {
                Text::DiscardPartial
            };
            actions = actions.child(
                Button::new("dock-discard", "")
                    .icon(Icon::Trash)
                    .style(ButtonStyle::Ghost)
                    .compact()
                    .tooltip(locale.text(tip))
                    .on_press(cx.listener(move |this, (), window, cx| {
                        this.confirm_discard_native_receive(&discard_id, has_saved, window, cx);
                    })),
            );
        }
        if extra_count > 0 {
            actions = actions.child(
                Self::button(
                    "dock-more-transfers",
                    locale.more_transfers_badge(extra_count),
                    Icon::Activity,
                    ButtonStyle::Ghost,
                    Action::Navigate(Page::Transfers),
                    cx,
                )
                .compact(),
            );
        } else if transfer.state != ReceiveTransferState::Completed {
            actions = actions.child(
                Self::button(
                    "dock-view-transfers",
                    "",
                    Icon::Activity,
                    ButtonStyle::Ghost,
                    Action::Navigate(Page::Transfers),
                    cx,
                )
                .compact()
                .tooltip(locale.text(Text::ViewTransfers)),
            );
        }
        if !transfer.is_active() {
            let dismiss_id = op_id;
            actions = actions.child(
                Button::new("dock-hide", "")
                    .icon(Icon::Close)
                    .style(ButtonStyle::Ghost)
                    .compact()
                    .tooltip(locale.text(Text::HideTransferSummary))
                    .on_press(cx.listener(move |this, (), _, cx| {
                        this.receive_ui.dismiss_dock_transfer(&dismiss_id);
                        cx.notify();
                    })),
            );
        }
        actions
    }

    fn append_dock_pause_and_recovery(
        mut actions: Div,
        transfer: &ReceiveTransfer,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        let op_id = transfer.operation_id.clone();
        if transfer.can_pause {
            let pause_id = op_id.clone();
            actions = actions.child(
                Button::new("dock-pause", "")
                    .icon(Icon::Pause)
                    .style(ButtonStyle::Ghost)
                    .compact()
                    .tooltip(locale.text(Text::PauseTransfer))
                    .on_press(cx.listener(move |this, (), _, cx| {
                        this.pause_native_receive(&pause_id, cx);
                    })),
            );
        } else if transfer.state == ReceiveTransferState::Pausing {
            actions = actions.child(
                Button::new("dock-pausing", "")
                    .icon(Icon::Pause)
                    .style(ButtonStyle::Ghost)
                    .compact()
                    .disabled(true)
                    .tooltip(locale.text(Text::Pausing)),
            );
        }
        match transfer.recovery_intent() {
            ReceiveRecoveryIntent::None | ReceiveRecoveryIntent::OpenLink => {}
            ReceiveRecoveryIntent::Resume => {
                actions = actions.child(
                    Button::new("dock-resume", locale.text(Text::Resume))
                        .icon(Icon::Play)
                        .style(ButtonStyle::Secondary)
                        .compact()
                        .on_press(cx.listener(move |this, (), _, cx| {
                            this.resume_native_receive(&op_id, cx);
                        })),
                );
            }
            ReceiveRecoveryIntent::Retry => {
                actions = actions.child(
                    Button::new("dock-resume", locale.text(Text::Retry))
                        .icon(Icon::Play)
                        .style(ButtonStyle::Primary)
                        .compact()
                        .on_press(cx.listener(move |this, (), _, cx| {
                            this.resume_native_receive(&op_id, cx);
                        })),
                );
            }
            ReceiveRecoveryIntent::Redownload => {
                actions = actions.child(
                    Button::new("dock-redownload", locale.text(Text::Redownload))
                        .icon(Icon::Refresh)
                        .style(ButtonStyle::Secondary)
                        .compact()
                        .on_press(cx.listener(move |this, (), _, cx| {
                            this.redownload_native_receive(&op_id, cx);
                        })),
                );
            }
            ReceiveRecoveryIntent::RetryOrRedownload => {
                let redl_id = op_id.clone();
                actions = actions
                    .child(
                        Button::new("dock-resume", locale.text(Text::Retry))
                            .icon(Icon::Play)
                            .style(ButtonStyle::Primary)
                            .compact()
                            .on_press(cx.listener(move |this, (), _, cx| {
                                this.resume_native_receive(&op_id, cx);
                            })),
                    )
                    .child(
                        Button::new("dock-redownload", "")
                            .icon(Icon::Refresh)
                            .style(ButtonStyle::Ghost)
                            .compact()
                            .tooltip(locale.text(Text::Redownload))
                            .on_press(cx.listener(move |this, (), _, cx| {
                                this.redownload_native_receive(&redl_id, cx);
                            })),
                    );
            }
            ReceiveRecoveryIntent::RedownloadOrRetry => {
                let retry_id = op_id.clone();
                actions = actions
                    .child(
                        Button::new("dock-redownload", locale.text(Text::Redownload))
                            .icon(Icon::Refresh)
                            .style(ButtonStyle::Primary)
                            .compact()
                            .on_press(cx.listener(move |this, (), _, cx| {
                                this.redownload_native_receive(&op_id, cx);
                            })),
                    )
                    .child(
                        Button::new("dock-resume", "")
                            .icon(Icon::Play)
                            .style(ButtonStyle::Ghost)
                            .compact()
                            .tooltip(locale.text(Text::Retry))
                            .on_press(cx.listener(move |this, (), _, cx| {
                                this.resume_native_receive(&retry_id, cx);
                            })),
                    );
            }
        }
        actions
    }
}
