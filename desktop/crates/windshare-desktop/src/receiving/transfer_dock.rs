use super::{
    browser::FooterScope,
    browser_table as table,
    state::{LONG_NAME_TOOLTIP_COLUMNS, display_width_columns, file_icon_for_name},
};
use crate::{
    desktop::Desktop,
    localization::{Language, Text, language},
    model::{Action, Page},
    transfers::{
        discard_action_tooltip, should_promote_retry_cleanup, transfer_status_presentation,
    },
};
use gpui::{Div, FontWeight, div, prelude::*, px};
use std::time::Instant;
use windshare_host::{
    Model, ReceiveRecoveryIntent, ReceiveSession, ReceiveTransfer, ReceiveTransferKind,
    ReceiveTransferState,
};
use windshare_ui::{
    Button, ButtonStyle, FONT, Icon, LARGE_BUTTON_HEIGHT, Theme, Tone, column, row,
    tabular_figures, text_tooltip,
};

#[cfg(test)]
#[path = "transfer_dock_tests.rs"]
mod tests;

/// Matches `LARGE_BUTTON_HEIGHT` plus symmetric 14px vertical padding so switching
/// between idle actions, active transfer progress, and completion never shifts the
/// file list above by even a single pixel.
pub(super) const EXPLORER_FOOTER_HEIGHT: f32 = LARGE_BUTTON_HEIGHT + 28.;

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
/// download scope so the unified bar can yield primary emphasis to "Open folder".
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
    } else if transfer.needs_attention() {
        1
    } else if matches!(
        transfer.state,
        ReceiveTransferState::Paused | ReceiveTransferState::Partial | ReceiveTransferState::Failed
    ) {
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
    // Only badge additional transfers that still require attention or are actively running;
    // historical completed downloads belong in Transfers without crowding the live bar.
    let extra_count = matched[1..]
        .iter()
        .filter(|transfer| transfer.state != ReceiveTransferState::Completed)
        .count();
    Some(ShareTransferDock {
        primary: matched[0],
        extra_count,
        represented_ops,
    })
}

fn dock_icon_and_tone(transfer: &ReceiveTransfer) -> (Icon, Tone) {
    let symbol = match transfer.state {
        ReceiveTransferState::Completed => Icon::Check,
        ReceiveTransferState::Failed | ReceiveTransferState::Partial => Icon::Alert,
        ReceiveTransferState::Paused if transfer.is_fault_paused() => Icon::Alert,
        _ => match transfer.kind {
            ReceiveTransferKind::File => file_icon_for_name(&transfer.name).0,
            ReceiveTransferKind::Directory => Icon::Folder,
            ReceiveTransferKind::Selection => Icon::Download,
        },
    };
    let tone = match transfer.state {
        ReceiveTransferState::Completed => Tone::Mint,
        ReceiveTransferState::Failed => Tone::Rose,
        ReceiveTransferState::Partial | ReceiveTransferState::Reconnecting => Tone::Peach,
        ReceiveTransferState::Paused if transfer.is_fault_paused() => Tone::Peach,
        ReceiveTransferState::Paused | ReceiveTransferState::Cancelled => Tone::Neutral,
        _ => Tone::Lavender,
    };
    (symbol, tone)
}

fn compact_transfer_subtitle(
    transfer: &ReceiveTransfer,
    locale: Language,
) -> (String, Option<Tone>) {
    let status = transfer_status_presentation(transfer);
    let (status_label, status_tone) = if let Some((badge_text, tone)) = status.status_badge {
        (Some(locale.text(badge_text)), Some(tone))
    } else {
        let tone = match transfer.state {
            ReceiveTransferState::Failed => Some(Tone::Rose),
            ReceiveTransferState::Partial | ReceiveTransferState::Reconnecting => Some(Tone::Peach),
            ReceiveTransferState::Paused if transfer.is_fault_paused() => Some(Tone::Peach),
            _ => None,
        };
        (status.caption.map(|text| locale.text(text)), tone)
    };
    let facts = Desktop::transfer_progress_facts(transfer, locale);
    let mut parts = Vec::new();
    if let Some(label) = status_label {
        parts.push(label.to_owned());
    }
    if !facts.is_empty() {
        parts.push(facts);
    }
    if let Some((badge_text, _)) = status.continuation_badge {
        parts.push(locale.text(badge_text).to_owned());
    }
    (parts.join(" · "), status_tone)
}

impl Desktop {
    /// Unified explorer bottom bar when a transfer owns the footer in place.
    /// Keeps the exact height of the idle action bar with a top-edge progress strip
    /// and left/right anchored telemetry so the file list never shifts or jitters.
    pub(super) fn explorer_transfer_bar(
        &self,
        theme: Theme,
        session: &ReceiveSession,
        dock: &ShareTransferDock<'_>,
        footer: &FooterScope,
        compact: bool,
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
        let completed = transfer.state == ReceiveTransferState::Completed;
        let motion = self.receive_ui.transfer_motion.progress_motion(transfer);
        let percent = (!completed)
            .then(|| transfer.progress_fraction())
            .flatten()
            .map(|ratio| format!("{:.0}%", (ratio * 100.0).trunc()));
        let show_eta = self
            .receive_ui
            .transfer_motion
            .should_show_eta(transfer, Instant::now());
        let live_rate = Self::transfer_live_rate(transfer, locale, show_eta);
        let (subtitle, subtitle_tone) = compact_transfer_subtitle(transfer, locale);
        let error_caption = Self::transfer_error_caption(theme, transfer, locale);

        let identity = row()
            .flex_1()
            .min_w_0()
            .gap(px(12.))
            .child(theme.icon_tile(symbol, tone, 38.))
            .child(
                column()
                    .flex_1()
                    .min_w_0()
                    .gap(px(2.))
                    .child({
                        let long_name =
                            display_width_columns(&display_name) > LONG_NAME_TOOLTIP_COLUMNS;
                        theme
                            .label(display_name.clone(), 15.)
                            .id("dock-transfer-name")
                            .font_weight(FontWeight::SEMIBOLD)
                            .line_height(px(22.))
                            .min_w_0()
                            .truncate()
                            .when(long_name, |node| node.tooltip(text_tooltip(display_name)))
                    })
                    .child(
                        theme
                            .caption(subtitle)
                            .h(px(20.))
                            .line_height(px(20.))
                            .font_features(tabular_figures())
                            .whitespace_nowrap()
                            .truncate()
                            .when_some(subtitle_tone, |el, accent| {
                                el.text_color(accent.text(theme))
                            }),
                    ),
            );

        let telemetry = (percent.is_some() || live_rate.is_some()).then(|| {
            row()
                .flex_shrink_0()
                .gap(px(8.))
                .pr(px(4.))
                .when_some(percent, |el, pct| {
                    el.child(
                        theme
                            .label(pct, 14.)
                            .font_family(FONT)
                            .font_weight(FontWeight::SEMIBOLD)
                            .font_features(tabular_figures())
                            .whitespace_nowrap()
                            .text_color(tone.text(theme)),
                    )
                })
                .when_some(live_rate, |el, rate| {
                    el.child(
                        theme
                            .caption(rate)
                            .font_features(tabular_figures())
                            .whitespace_nowrap(),
                    )
                })
        });

        column()
            .relative()
            .flex_shrink_0()
            .border_t_1()
            .border_color(theme.border())
            .bg(theme.surface())
            .when_some(motion, |el, bar_motion| {
                el.child(
                    theme
                        .edge_progress(bar_motion, tone, cx.reduce_motion())
                        .absolute()
                        .top(px(-1.))
                        .left_0()
                        .right_0(),
                )
            })
            .child(
                row()
                    .min_h(px(EXPLORER_FOOTER_HEIGHT))
                    .justify_between()
                    .gap(px(14.))
                    .px(px(table::GUTTER))
                    .py(px(14.))
                    .child(identity)
                    .child(
                        row()
                            .flex_shrink_0()
                            .gap(px(8.))
                            .when_some(telemetry, gpui::ParentElement::child)
                            .child(Self::dock_transfer_actions(
                                session,
                                transfer,
                                dock.extra_count,
                                footer,
                                compact,
                                cx,
                            )),
                    ),
            )
            .when_some(error_caption, |col, caption| {
                col.child(div().px(px(table::GUTTER)).pb(px(12.)).child(caption))
            })
    }

    fn dock_transfer_actions(
        session: &ReceiveSession,
        transfer: &ReceiveTransfer,
        extra_count: usize,
        footer: &FooterScope,
        compact: bool,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        let op_id = transfer.operation_id.clone();
        let mut actions = row().gap(px(if compact { 6. } else { 8. })).flex_shrink_0();

        if transfer.state == ReceiveTransferState::Completed {
            actions = Self::append_completed_bar_actions(
                actions,
                session,
                transfer,
                extra_count,
                footer,
                compact,
                cx,
            );
            return actions.child(Self::dock_dismiss_button(op_id, cx));
        }

        if transfer.can_reveal_output() {
            let target = transfer.reveal_target().to_owned();
            actions = actions.child(
                Button::new("dock-open-folder", "")
                    .icon(Icon::Folder)
                    .style(ButtonStyle::Ghost)
                    .compact()
                    .tooltip(locale.text(Text::OpenFolder))
                    .on_press(cx.listener(move |this, (), _, cx| {
                        this.reveal_received_path(&target, cx);
                    })),
            );
        }
        actions = Self::append_dock_pause_and_recovery(actions, transfer, cx);
        if transfer.can_discard {
            let discard_id = op_id.clone();
            let confirm = transfer.has_reusable_progress();
            let button = if should_promote_retry_cleanup(transfer) {
                Button::new("dock-discard", locale.text(Text::RetryCleanup))
                    .icon(Icon::Refresh)
                    .style(ButtonStyle::Secondary)
                    .compact()
            } else {
                let tip = discard_action_tooltip(transfer);
                Button::new("dock-discard", "")
                    .icon(Icon::Trash)
                    .style(ButtonStyle::Ghost)
                    .compact()
                    .tooltip(locale.text(tip))
            };
            actions = actions.child(button.on_press(cx.listener(move |this, (), window, cx| {
                this.confirm_discard_native_receive(&discard_id, confirm, window, cx);
            })));
        }
        actions = Self::append_dock_transfers_link(actions, extra_count, true, compact, cx);
        if !transfer.is_active() {
            actions = actions.child(Self::dock_dismiss_button(op_id, cx));
        }
        actions
    }

    fn append_completed_bar_actions(
        mut actions: Div,
        session: &ReceiveSession,
        transfer: &ReceiveTransfer,
        extra_count: usize,
        footer: &FooterScope,
        compact: bool,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        let session_id = session.session_id.clone();
        let scope_path = footer.scope_path.clone();
        let scope_name = session.current_directory_display_name().map(str::to_owned);
        let can_download = session.can_download();

        actions = Self::append_dock_transfers_link(actions, extra_count, false, compact, cx);

        if footer.completed_scope == CompletedScopeMatch::ExactScope {
            let redownload = if compact {
                Button::new("dock-scope-redownload", "")
                    .icon(Icon::Refresh)
                    .style(ButtonStyle::Ghost)
                    .compact()
                    .tooltip(locale.text(Text::Redownload))
            } else {
                Button::new("dock-scope-redownload", locale.text(Text::Redownload))
                    .icon(Icon::Refresh)
                    .style(ButtonStyle::Secondary)
            };
            actions = actions.child(redownload.disabled(!can_download).on_press(cx.listener(
                move |this, (), window, cx| {
                    this.download_explorer_selection(
                        session_id.clone(),
                        scope_path.clone(),
                        scope_name.clone(),
                        window,
                        cx,
                    );
                },
            )));
            if transfer.can_reveal_output() {
                let target = transfer.reveal_target().to_owned();
                let mut open = Button::new("dock-open-folder", locale.text(Text::OpenFolder))
                    .icon(Icon::Folder)
                    .style(ButtonStyle::Primary);
                if compact {
                    open = open.compact();
                }
                actions = actions.child(open.on_press(cx.listener(move |this, (), _, cx| {
                    this.reveal_received_path(&target, cx);
                })));
            }
            return actions;
        }

        if transfer.can_reveal_output() {
            let target = transfer.reveal_target().to_owned();
            let open = if compact {
                Button::new("dock-open-folder", "")
                    .icon(Icon::Folder)
                    .style(ButtonStyle::Ghost)
                    .compact()
                    .tooltip(locale.text(Text::OpenFolder))
            } else {
                Button::new("dock-open-folder", locale.text(Text::OpenFolder))
                    .icon(Icon::Folder)
                    .style(ButtonStyle::Secondary)
            };
            actions = actions.child(open.on_press(cx.listener(move |this, (), _, cx| {
                this.reveal_received_path(&target, cx);
            })));
        }
        let scope_label = if footer.in_subdir {
            locale.text(Text::ReceiveCurrentFolder)
        } else {
            locale.text(Text::ReceiveAll)
        };
        let scope_style = if footer.completed_scope == CompletedScopeMatch::WholeShare {
            ButtonStyle::Secondary
        } else {
            ButtonStyle::Primary
        };
        let mut scope_btn = Button::new("dock-scope-download", scope_label)
            .icon(Icon::Download)
            .style(scope_style);
        if compact {
            scope_btn = scope_btn.compact();
        }
        actions.child(scope_btn.disabled(!can_download).on_press(cx.listener(
            move |this, (), window, cx| {
                this.download_explorer_selection(
                    session_id.clone(),
                    scope_path.clone(),
                    scope_name.clone(),
                    window,
                    cx,
                );
            },
        )))
    }

    fn append_dock_transfers_link(
        mut actions: Div,
        extra_count: usize,
        show_icon_when_single: bool,
        compact: bool,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        if extra_count > 0 {
            let badge = locale.more_transfers_badge(extra_count);
            let button = if compact {
                Self::button(
                    "dock-more-transfers",
                    "",
                    Icon::Activity,
                    ButtonStyle::Ghost,
                    Action::Navigate(Page::Transfers),
                    cx,
                )
                .compact()
                .tooltip(badge)
            } else {
                Self::button(
                    "dock-more-transfers",
                    badge,
                    Icon::Activity,
                    ButtonStyle::Ghost,
                    Action::Navigate(Page::Transfers),
                    cx,
                )
                .compact()
            };
            actions = actions.child(button);
        } else if show_icon_when_single {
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
        actions
    }

    fn dock_dismiss_button(operation_id: String, cx: &Context<Self>) -> Button {
        let locale = language(cx);
        Button::new("dock-hide", "")
            .icon(Icon::Close)
            .style(ButtonStyle::Ghost)
            .compact()
            .tooltip(locale.text(Text::HideTransferSummary))
            .on_press(cx.listener(move |this, (), _, cx| {
                this.receive_ui.dismiss_dock_transfer(&operation_id);
                cx.notify();
            }))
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
                        .on_press(cx.listener(move |this, (), window, cx| {
                            this.confirm_redownload_native_receive(&op_id, window, cx);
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
                            .on_press(cx.listener(move |this, (), window, cx| {
                                this.confirm_redownload_native_receive(&redl_id, window, cx);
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
                            .on_press(cx.listener(move |this, (), window, cx| {
                                this.confirm_redownload_native_receive(&op_id, window, cx);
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
