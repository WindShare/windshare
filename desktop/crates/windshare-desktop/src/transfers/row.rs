use super::state::{discard_action_tooltip, should_promote_retry_cleanup};
use crate::{
    desktop::Desktop,
    localization::{Language, Text, language},
    model::{Action, Transfer, TransferState},
    receiving::{
        LONG_NAME_TOOLTIP_COLUMNS, PendingResumeTarget, display_width_columns, file_icon_for_name,
        short_folder_name,
    },
};
use gpui::{Div, div, prelude::*, px};
use std::time::Instant;
use windshare_host::{
    ReceiveRecoveryIntent, ReceiveTransfer, ReceiveTransferKind, ReceiveTransferState,
};
use windshare_ui::{
    Button, ButtonStyle, FONT, Icon, Theme, Tone, column, row, tabular_figures, text_tooltip,
};

impl Desktop {
    pub(super) fn native_transfer_row(
        &self,
        theme: Theme,
        index: usize,
        transfer: &ReceiveTransfer,
        compact: bool,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        let (symbol, tone) = native_transfer_icon(transfer);
        let display_name = if transfer.name.is_empty() {
            locale.text(Text::UnfinishedDownloadFallback).to_owned()
        } else {
            Language::safe_display_name(&transfer.name)
        };
        let completed = transfer.state == ReceiveTransferState::Completed;
        let fraction = (!completed).then(|| transfer.progress_fraction()).flatten();
        let percent = fraction.map(|ratio| format!("{:.0}%", (ratio * 100.0).trunc()));
        let show_bar = transfer.shows_row_progress_bar();
        let motion = show_bar
            .then(|| self.receive_ui.transfer_motion.progress_motion(transfer))
            .flatten();
        let show_eta = self
            .receive_ui
            .transfer_motion
            .should_show_eta(transfer, Instant::now());
        let metrics = Self::transfer_metrics_summary(transfer, locale, show_eta);
        let expanded = self.expanded_transfer.is_expanded(transfer);
        let stack_actions = compact && should_stack_transfer_actions(transfer);

        row()
            .px(px(if compact { 16. } else { 20. }))
            .py(px(if compact { 14. } else { 16. }))
            .gap(px(14.))
            .items_start()
            .child(theme.icon_tile(symbol, tone, 40.))
            .child(
                column()
                    .flex_1()
                    .min_w_0()
                    .gap(px(8.))
                    .child(
                        row()
                            .justify_between()
                            .gap(px(12.))
                            .child({
                                let long_name = display_width_columns(&display_name)
                                    > LONG_NAME_TOOLTIP_COLUMNS;
                                theme
                                    .heading(display_name.clone(), 16.)
                                    .id(("rx-transfer-name", index))
                                    .flex_1()
                                    .min_w_0()
                                    .truncate()
                                    .when(long_name, |node| {
                                        node.tooltip(text_tooltip(display_name))
                                    })
                            })
                            .child(
                                row()
                                    .gap(px(8.))
                                    .flex_shrink_0()
                                    .when_some(percent, |el, pct| {
                                        el.child(
                                            theme
                                                .label(pct, 14.)
                                                .font_family(FONT)
                                                .font_features(tabular_figures())
                                                .text_color(tone.text(theme)),
                                        )
                                    })
                                    .when(!stack_actions, |el| {
                                        el.child(Self::native_transfer_actions(
                                            index, transfer, expanded, cx,
                                        ))
                                    }),
                            ),
                    )
                    .when_some(motion, |col, bar_motion| {
                        col.child(theme.smooth_progress(bar_motion, tone, cx.reduce_motion()))
                    })
                    .child(
                        row()
                            .justify_between()
                            .flex_wrap()
                            .gap(px(8.))
                            .child(Self::transfer_meta_left(theme, index, transfer, locale))
                            .when(!metrics.is_empty(), |el| {
                                el.child(theme.caption(metrics).font_features(tabular_figures()))
                            }),
                    )
                    .when(!expanded, |col| {
                        col.when_some(
                            Self::transfer_error_caption(theme, transfer, locale),
                            gpui::ParentElement::child,
                        )
                    })
                    .when(stack_actions, |col| {
                        col.child(
                            div().pt(px(2.)).child(Self::native_transfer_actions(
                                index, transfer, expanded, cx,
                            )),
                        )
                    })
                    .when(expanded, |col| {
                        col.child(Self::transfer_details_panel(theme, transfer, locale))
                    }),
            )
    }

    fn transfer_meta_left(
        theme: Theme,
        index: usize,
        transfer: &ReceiveTransfer,
        locale: Language,
    ) -> Div {
        let folder_label = locale.save_to_folder(&short_folder_name(&transfer.destination_root));
        let full_target = Language::safe_display_name(transfer.reveal_target());
        let folder_node = div()
            .id(("rx-dest-tip", index))
            .child(theme.caption(folder_label))
            .when(!full_target.is_empty(), |el| {
                el.tooltip(text_tooltip(full_target))
            });
        row()
            .gap(px(8.))
            .flex_wrap()
            .child(Self::transfer_status_and_route(theme, transfer, locale))
            .child(theme.caption("·"))
            .child(folder_node)
    }

    fn native_transfer_actions(
        index: usize,
        transfer: &ReceiveTransfer,
        expanded: bool,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        let op_id = transfer.operation_id.clone();
        let mut actions = row().gap(px(6.)).flex_wrap().flex_shrink_0();

        if transfer.can_reveal_output() {
            let target = transfer.reveal_target().to_owned();
            let completed = transfer.state == ReceiveTransferState::Completed;
            let button = if completed {
                Button::new(("rx-open", index), locale.text(Text::OpenFolder))
                    .icon(Icon::Folder)
                    .style(ButtonStyle::Secondary)
                    .compact()
            } else {
                Button::new(("rx-open", index), "")
                    .icon(Icon::Folder)
                    .style(ButtonStyle::Ghost)
                    .compact()
                    .tooltip(locale.text(Text::OpenFolder))
            };
            actions = actions.child(button.on_press(cx.listener(move |this, (), _, cx| {
                this.reveal_received_path(&target, cx);
            })));
        }

        if let Some(directory) = transfer.cleanup_review_directory() {
            actions = actions.child(
                Button::new(("rx-review", index), locale.text(Text::OpenTemporaryFolder))
                    .style(ButtonStyle::Ghost)
                    .compact()
                    .on_press(cx.listener(move |this, (), _, cx| {
                        this.reveal_received_path(&directory.to_string_lossy(), cx);
                    })),
            );
        }

        actions = Self::append_pause_action(actions, index, transfer, cx);
        actions = Self::append_recovery_actions(actions, index, transfer, cx);

        if transfer.can_discard {
            let discard_id = op_id.clone();
            let button = if should_promote_retry_cleanup(transfer) {
                Button::new(("rx-discard", index), locale.text(Text::RetryCleanup))
                    .icon(Icon::Refresh)
                    .style(ButtonStyle::Secondary)
                    .compact()
            } else {
                let tip = discard_action_tooltip(transfer);
                Button::new(("rx-discard", index), "")
                    .icon(Icon::Trash)
                    .style(ButtonStyle::Ghost)
                    .compact()
                    .tooltip(locale.text(tip))
            };
            actions = actions.child(button.on_press(cx.listener(move |this, (), window, cx| {
                this.confirm_discard_native_receive(&discard_id, window, cx);
            })));
        }
        if transfer.can_dismiss {
            let dismiss_id = op_id.clone();
            actions = actions.child(
                Button::new(("rx-dismiss", index), "")
                    .icon(Icon::Close)
                    .style(ButtonStyle::Ghost)
                    .compact()
                    .tooltip(locale.text(Text::Dismiss))
                    .on_press(cx.listener(move |this, (), _, cx| {
                        this.dismiss_native_receive(&dismiss_id, cx);
                    })),
            );
        }
        if transfer.has_details() {
            let toggle_id = op_id;
            let (icon_kind, tip) = if expanded {
                (Icon::ChevronUp, Text::HideDetails)
            } else {
                (Icon::ChevronDown, Text::Details)
            };
            actions = actions.child(
                Button::new(("rx-details", index), "")
                    .icon(icon_kind)
                    .style(ButtonStyle::Ghost)
                    .compact()
                    .tooltip(locale.text(tip))
                    .on_press(cx.listener(move |this, (), _, cx| {
                        if let crate::live::Runtime::Native(session) = &this.runtime {
                            this.expanded_transfer
                                .toggle(&toggle_id, &session.model(cx).receives);
                            cx.notify();
                        }
                    })),
            );
        }
        actions
    }

    fn append_pause_action(
        mut actions: Div,
        index: usize,
        transfer: &ReceiveTransfer,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        if transfer.can_pause {
            let pause_id = transfer.operation_id.clone();
            actions = actions.child(
                Button::new(("rx-pause", index), "")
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
                Button::new(("rx-pausing", index), "")
                    .icon(Icon::Pause)
                    .style(ButtonStyle::Ghost)
                    .compact()
                    .disabled(true)
                    .tooltip(locale.text(Text::Pausing)),
            );
        }
        actions
    }

    fn append_recovery_actions(
        mut actions: Div,
        index: usize,
        transfer: &ReceiveTransfer,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        let op_id = transfer.operation_id.clone();
        match transfer.recovery_intent() {
            ReceiveRecoveryIntent::None => {}
            ReceiveRecoveryIntent::Resume => {
                actions = actions.child(
                    Button::new(("rx-resume", index), locale.text(Text::Resume))
                        .icon(Icon::Play)
                        .style(ButtonStyle::Secondary)
                        .compact()
                        .tooltip(locale.text(Text::ResumeTransfer))
                        .on_press(cx.listener(move |this, (), _, cx| {
                            this.resume_native_receive(&op_id, cx);
                        })),
                );
            }
            ReceiveRecoveryIntent::Retry => {
                actions = actions.child(
                    Button::new(("rx-resume", index), locale.text(Text::Retry))
                        .icon(Icon::Play)
                        .style(ButtonStyle::Secondary)
                        .compact()
                        .on_press(cx.listener(move |this, (), _, cx| {
                            this.resume_native_receive(&op_id, cx);
                        })),
                );
            }
            ReceiveRecoveryIntent::Redownload => {
                actions = actions.child(
                    Button::new(("rx-redownload", index), locale.text(Text::Redownload))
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
                        Button::new(("rx-resume", index), locale.text(Text::Retry))
                            .icon(Icon::Play)
                            .style(ButtonStyle::Secondary)
                            .compact()
                            .on_press(cx.listener(move |this, (), _, cx| {
                                this.resume_native_receive(&op_id, cx);
                            })),
                    )
                    .child(
                        Button::new(("rx-redownload", index), locale.text(Text::Redownload))
                            .icon(Icon::Refresh)
                            .style(ButtonStyle::Ghost)
                            .compact()
                            .on_press(cx.listener(move |this, (), window, cx| {
                                this.confirm_redownload_native_receive(&redl_id, window, cx);
                            })),
                    );
            }
            ReceiveRecoveryIntent::RedownloadOrRetry => {
                let retry_id = op_id.clone();
                actions = actions
                    .child(
                        Button::new(("rx-redownload", index), locale.text(Text::Redownload))
                            .icon(Icon::Refresh)
                            .style(ButtonStyle::Secondary)
                            .compact()
                            .on_press(cx.listener(move |this, (), window, cx| {
                                this.confirm_redownload_native_receive(&op_id, window, cx);
                            })),
                    )
                    .child(
                        Button::new(("rx-resume", index), locale.text(Text::Retry))
                            .icon(Icon::Play)
                            .style(ButtonStyle::Ghost)
                            .compact()
                            .on_press(cx.listener(move |this, (), _, cx| {
                                this.resume_native_receive(&retry_id, cx);
                            })),
                    );
            }
            ReceiveRecoveryIntent::OpenLink => {
                let target = PendingResumeTarget::from_transfer(transfer, locale);
                actions = actions.child(
                    Button::new(("rx-open-link", index), locale.text(Text::OpenLink))
                        .icon(Icon::Link)
                        .style(ButtonStyle::Secondary)
                        .compact()
                        .on_press(cx.listener(move |this, (), window, cx| {
                            this.open_receive_for_resume(target.clone(), window, cx);
                        })),
                );
            }
        }
        actions
    }

    pub(super) fn preview_transfer_row(
        &self,
        theme: Theme,
        index: usize,
        transfer: &Transfer,
        compact: bool,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        let paused = transfer.state == TransferState::Paused;
        let complete = transfer.state == TransferState::Complete;
        row()
            .px(px(if compact { 16. } else { 20. }))
            .py(px(if compact { 14. } else { 16. }))
            .gap(px(14.))
            .items_start()
            .child(theme.icon_tile(transfer.symbol, transfer.tone, 40.))
            .child(
                column()
                    .flex_1()
                    .min_w_0()
                    .gap(px(8.))
                    .child(
                        row()
                            .justify_between()
                            .gap(px(12.))
                            .child(
                                theme
                                    .heading(transfer.name, 16.)
                                    .flex_1()
                                    .min_w_0()
                                    .truncate(),
                            )
                            .child(
                                row()
                                    .gap(px(8.))
                                    .flex_shrink_0()
                                    .when(!complete, |el| {
                                        el.child(
                                            theme
                                                .label(
                                                    format!(
                                                        "{:.0}%",
                                                        (transfer.progress * 100.).trunc()
                                                    ),
                                                    14.,
                                                )
                                                .font_family(FONT)
                                                .text_color(transfer.tone.text(theme)),
                                        )
                                    })
                                    .child(
                                        Self::button(
                                            ("transfer-toggle", index),
                                            "",
                                            if complete {
                                                Icon::Check
                                            } else if paused {
                                                Icon::Play
                                            } else {
                                                Icon::Pause
                                            },
                                            ButtonStyle::Ghost,
                                            Action::ToggleTransfer(index),
                                            cx,
                                        )
                                        .compact()
                                        .disabled(complete)
                                        .tooltip(
                                            if complete {
                                                locale.text(Text::TransferComplete)
                                            } else if paused {
                                                locale.text(Text::ResumeTransfer)
                                            } else {
                                                locale.text(Text::PauseTransfer)
                                            },
                                        ),
                                    ),
                            ),
                    )
                    .when(!complete, |col| {
                        col.child(theme.progress(
                            transfer.progress,
                            if paused { Tone::Neutral } else { transfer.tone },
                        ))
                    })
                    .child(
                        row()
                            .justify_between()
                            .flex_wrap()
                            .gap(px(8.))
                            .child(
                                row()
                                    .gap(px(8.))
                                    .child(theme.caption(if complete {
                                        locale.text(Text::Complete)
                                    } else if paused {
                                        locale.text(Text::Paused)
                                    } else {
                                        locale.text(Text::Transferring)
                                    }))
                                    .child(theme.caption("·"))
                                    .child(theme.caption(transfer.detail(locale))),
                            )
                            .when(
                                self.preview_transfer_details && !paused && !complete,
                                |el| {
                                    el.child(theme.caption(locale.transfer_rate(
                                        transfer.rate_bytes_per_second,
                                        transfer.remaining_seconds,
                                    )))
                                },
                            ),
                    ),
            )
    }
}

fn should_stack_transfer_actions(transfer: &ReceiveTransfer) -> bool {
    let mut labeled_buttons =
        usize::from(transfer.attention == ReceiveTransfer::ATTENTION_UNCLAIMED_STAGE);
    let mut icon_buttons = 0usize;
    if transfer.can_reveal_output() {
        if transfer.state == ReceiveTransferState::Completed {
            labeled_buttons += 1;
        } else {
            icon_buttons += 1;
        }
    }
    if transfer.can_pause || transfer.state == ReceiveTransferState::Pausing {
        icon_buttons += 1;
    }
    match transfer.recovery_intent() {
        ReceiveRecoveryIntent::None => {}
        ReceiveRecoveryIntent::RetryOrRedownload | ReceiveRecoveryIntent::RedownloadOrRetry => {
            labeled_buttons += 2;
        }
        ReceiveRecoveryIntent::Resume
        | ReceiveRecoveryIntent::Retry
        | ReceiveRecoveryIntent::Redownload
        | ReceiveRecoveryIntent::OpenLink => {
            labeled_buttons += 1;
        }
    }
    if should_promote_retry_cleanup(transfer) {
        labeled_buttons += 1;
    } else if transfer.can_discard {
        icon_buttons += 1;
    }
    if transfer.can_dismiss {
        icon_buttons += 1;
    }
    if transfer.has_details() {
        icon_buttons += 1;
    }
    labeled_buttons >= 2 || (labeled_buttons >= 1 && icon_buttons >= 2)
}

fn native_transfer_icon(transfer: &ReceiveTransfer) -> (Icon, Tone) {
    let symbol = match transfer.kind {
        ReceiveTransferKind::File => file_icon_for_name(&transfer.name).0,
        ReceiveTransferKind::Directory => Icon::Folder,
        ReceiveTransferKind::Selection => Icon::Download,
    };
    let tone = match transfer.state {
        ReceiveTransferState::Completed => Tone::Mint,
        ReceiveTransferState::Failed => Tone::Rose,
        ReceiveTransferState::Partial | ReceiveTransferState::Reconnecting => Tone::Peach,
        ReceiveTransferState::Paused if transfer.is_fault_paused() => Tone::Peach,
        ReceiveTransferState::Paused | ReceiveTransferState::Cancelled => Tone::Neutral,
        _ if transfer.external_running => Tone::Neutral,
        _ => Tone::Lavender,
    };
    (symbol, tone)
}
