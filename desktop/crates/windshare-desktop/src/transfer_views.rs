use crate::{
    desktop::Desktop,
    live::Runtime,
    localization::{Language, Text, language},
    model::{Action, Transfer, TransferState},
    motion::{SpiritMood, scaled_spirit},
    receiving::{content_path_text, file_icon_for_name, short_folder_name},
};
use gpui::{Div, prelude::*, px};
use std::fmt::Write as _;
use windshare_host::{ReceiveTransfer, ReceiveTransferKind, ReceiveTransferState};
use windshare_ui::{Button, ButtonStyle, FONT, Icon, Theme, Tone, column, row};

const MAX_ITEM_FAILURE_HINTS: usize = 2;

impl Desktop {
    pub fn transfers_page(&self, theme: Theme, cx: &Context<Self>) -> Div {
        if self.runtime.is_preview() {
            return self.preview_transfers_page(theme, cx);
        }
        self.native_transfers_page(theme, cx)
    }

    fn native_transfers_page(&self, theme: Theme, cx: &Context<Self>) -> Div {
        let locale = language(cx);
        let Runtime::Native(session) = &self.runtime else {
            return column();
        };
        let receives = &session.model(cx).receives;
        if receives.is_empty() {
            return theme
                .card()
                .rounded(px(24.))
                .p(px(44.))
                .items_center()
                .gap(px(18.))
                .child(scaled_spirit(
                    "empty-transfers-spirit",
                    SpiritMood::Idle,
                    Tone::Lavender,
                    0.72,
                    cx.reduce_motion(),
                ))
                .child(theme.heading(locale.text(Text::NoTransfers), 22.))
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
                );
        }

        let active = receives.iter().filter(|item| item.is_active()).count();
        theme
            .card()
            .p(px(28.))
            .gap(px(22.))
            .child(theme.section_header(
                locale.text(Text::FileTransfers),
                &locale.active_transfers(active),
            ))
            .children(receives.iter().enumerate().map(|(index, transfer)| {
                column()
                    .gap(px(22.))
                    .child(self.native_transfer_row(theme, index, transfer, cx))
                    .when(index + 1 < receives.len(), |el| el.child(theme.separator()))
            }))
    }

    fn native_transfer_row(
        &self,
        theme: Theme,
        index: usize,
        transfer: &ReceiveTransfer,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        let (symbol, tone) = native_transfer_icon(transfer);
        let display_name = if transfer.name.is_empty() {
            locale.text(Text::UnfinishedDownloadFallback).to_owned()
        } else {
            Language::safe_display_name(&transfer.name)
        };
        let folder_label = locale.save_to_folder(&short_folder_name(&transfer.destination_root));
        let fraction = transfer.progress_fraction();
        let percent = fraction.map(|ratio| format!("{:.0}%", (ratio * 100.0).trunc()));
        let show_bar = fraction.is_some()
            && (transfer.is_active()
                || transfer.state == ReceiveTransferState::Completed
                || transfer.state == ReceiveTransferState::Paused);
        let show_indeterminate = fraction.is_none() && transfer.is_active();
        let metrics = Self::transfer_metrics_summary(transfer, locale);
        let expanded = self.expanded_transfer_id.as_deref() == Some(transfer.operation_id.as_str());

        row()
            .gap(px(18.))
            .items_start()
            .child(theme.icon_tile(symbol, tone, 48.))
            .child(
                column()
                    .flex_1()
                    .min_w_0()
                    .gap(px(10.))
                    .child(
                        row()
                            .justify_between()
                            .gap(px(12.))
                            .child(
                                column()
                                    .flex_1()
                                    .min_w_0()
                                    .gap(px(4.))
                                    .child(theme.heading(display_name, 17.).truncate())
                                    .child(theme.caption(folder_label)),
                            )
                            .when_some(percent, |el, pct| {
                                el.child(
                                    theme
                                        .label(pct, 15.)
                                        .font_family(FONT)
                                        .text_color(tone.text(theme)),
                                )
                            }),
                    )
                    .when(show_bar, |col| {
                        col.when_some(fraction, |inner, ratio| {
                            inner.child(theme.progress(ratio, tone))
                        })
                    })
                    .when(show_indeterminate, |col| {
                        col.child(theme.indeterminate_progress(tone, cx.reduce_motion()))
                    })
                    .child(
                        row()
                            .justify_between()
                            .flex_wrap()
                            .gap(px(10.))
                            .child(Self::transfer_status_and_route(theme, transfer, locale))
                            .when(!metrics.is_empty(), |el| el.child(theme.caption(metrics))),
                    )
                    .when(!expanded, |col| {
                        col.when_some(
                            Self::transfer_error_caption(theme, transfer, locale),
                            gpui::ParentElement::child,
                        )
                    })
                    .when(expanded, |col| {
                        col.child(Self::transfer_details_panel(theme, transfer, locale))
                    }),
            )
            .child(Self::native_transfer_actions(index, transfer, expanded, cx))
    }

    fn native_transfer_actions(
        index: usize,
        transfer: &ReceiveTransfer,
        expanded: bool,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        let op_id = transfer.operation_id.clone();
        let mut actions = row().gap(px(6.)).flex_shrink_0();

        if transfer.state == ReceiveTransferState::Completed {
            let target = transfer.reveal_target().to_owned();
            actions = actions.child(
                Button::new(("rx-open", index), locale.text(Text::OpenFolder))
                    .icon(Icon::Folder)
                    .style(ButtonStyle::Secondary)
                    .compact()
                    .on_press(cx.listener(move |this, (), _, cx| {
                        this.reveal_received_path(&target, cx);
                    })),
            );
        }
        if transfer.can_pause {
            let pause_id = op_id.clone();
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
        if transfer.can_resume {
            let resume_id = op_id.clone();
            let (label, tip) = if transfer.state == ReceiveTransferState::Paused {
                (Text::Resume, Text::ResumeTransfer)
            } else {
                (Text::Retry, Text::Retry)
            };
            actions = actions.child(
                Button::new(("rx-resume", index), locale.text(label))
                    .icon(Icon::Play)
                    .style(ButtonStyle::Secondary)
                    .compact()
                    .tooltip(locale.text(tip))
                    .on_press(cx.listener(move |this, (), _, cx| {
                        this.resume_native_receive(&resume_id, cx);
                    })),
            );
        } else if transfer.needs_link {
            actions = actions.child(
                Self::button(
                    ("rx-open-link", index),
                    locale.text(Text::OpenLink),
                    Icon::Link,
                    ButtonStyle::Secondary,
                    Action::OpenReceiveLinkEntry,
                    cx,
                )
                .compact(),
            );
        } else if transfer.can_redownload {
            let redl_id = op_id.clone();
            actions = actions.child(
                Button::new(("rx-redownload", index), locale.text(Text::Redownload))
                    .icon(Icon::Refresh)
                    .style(ButtonStyle::Secondary)
                    .compact()
                    .on_press(cx.listener(move |this, (), _, cx| {
                        this.redownload_native_receive(&redl_id, cx);
                    })),
            );
        }
        if transfer.can_discard {
            let discard_id = op_id.clone();
            let has_saved = transfer.has_saved_partial_data();
            let tip = if transfer.attention == "cleanup_pending" {
                Text::RetryCleanup
            } else {
                Text::DiscardPartial
            };
            actions = actions.child(
                Button::new(("rx-discard", index), "")
                    .icon(Icon::Trash)
                    .style(ButtonStyle::Ghost)
                    .compact()
                    .tooltip(locale.text(tip))
                    .on_press(cx.listener(move |this, (), window, cx| {
                        this.confirm_discard_native_receive(&discard_id, has_saved, window, cx);
                    })),
            );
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
                        if this.expanded_transfer_id.as_deref() == Some(toggle_id.as_str()) {
                            this.expanded_transfer_id = None;
                        } else {
                            this.expanded_transfer_id = Some(toggle_id.clone());
                        }
                        cx.notify();
                    })),
            );
        }
        actions
    }

    pub(crate) fn transfer_status_and_route(
        theme: Theme,
        transfer: &ReceiveTransfer,
        locale: Language,
    ) -> Div {
        let status_text = if transfer.external_running {
            Text::RunningElsewhere
        } else if transfer.needs_link {
            Text::OpenLinkToResume
        } else if transfer.attention == "cleanup_pending" {
            Text::NeedsCleanup
        } else if !transfer.attention.is_empty() {
            Text::NeedsAttention
        } else {
            match transfer.state {
                ReceiveTransferState::Preparing => Text::PreparingDownload,
                ReceiveTransferState::Downloading => Text::Transferring,
                ReceiveTransferState::Reconnecting => Text::Reconnecting,
                ReceiveTransferState::Pausing => Text::Pausing,
                ReceiveTransferState::Paused => Text::Paused,
                ReceiveTransferState::Completed => Text::Complete,
                ReceiveTransferState::Partial => Text::PartialTransfer,
                ReceiveTransferState::Failed => Text::TransferFailed,
                ReceiveTransferState::Cancelled => Text::TransferCancelled,
            }
        };
        let show_route = transfer.is_active();
        row()
            .gap(px(8.))
            .flex_wrap()
            .child(theme.caption(locale.text(status_text)))
            .when(show_route, |el| {
                el.when_some(transfer.content_path, |inner, path| {
                    let (label, tone) = content_path_text(path);
                    inner.child(theme.badge(locale.text(label), tone))
                })
            })
            .when(transfer.share_stopped && !transfer.is_active(), |el| {
                el.child(theme.badge(locale.text(Text::ShareEnded), Tone::Neutral))
            })
            .when(transfer.attention == "cleanup_pending", |el| {
                el.child(theme.badge(locale.text(Text::NeedsCleanup), Tone::Peach))
            })
            .when(
                !transfer.attention.is_empty() && transfer.attention != "cleanup_pending",
                |el| el.child(theme.badge(locale.text(Text::NeedsAttention), Tone::Rose)),
            )
    }

    pub(crate) fn transfer_metrics_summary(transfer: &ReceiveTransfer, locale: Language) -> String {
        let mut parts = Vec::new();
        if transfer.retained && transfer.state != ReceiveTransferState::Completed {
            if transfer.discovery_complete && transfer.discovered_bytes > 0 {
                parts.push(format!(
                    "{} / {}",
                    Language::format_bytes(transfer.completed_bytes),
                    Language::format_bytes(transfer.discovered_bytes)
                ));
            } else if transfer.completed_bytes > 0 {
                parts.push(locale.saved_bytes_label(transfer.completed_bytes));
            }
            if transfer.published_files > 0 {
                parts.push(
                    locale.files(usize::try_from(transfer.published_files).unwrap_or(usize::MAX)),
                );
            }
            return parts.join(" · ");
        }

        if transfer.state == ReceiveTransferState::Completed {
            let total = transfer.discovered_bytes.max(transfer.completed_bytes);
            if total > 0 {
                parts.push(Language::format_bytes(total));
            }
        } else if transfer.discovery_complete && transfer.discovered_bytes > 0 {
            parts.push(format!(
                "{} / {}",
                Language::format_bytes(transfer.completed_bytes),
                Language::format_bytes(transfer.discovered_bytes)
            ));
        } else if transfer.completed_bytes > 0 {
            parts.push(Language::format_bytes(transfer.completed_bytes));
        }

        if transfer.discovered_files > 1 {
            if transfer.discovery_complete {
                parts.push(
                    locale.files_progress(transfer.published_files, transfer.discovered_files),
                );
            } else {
                parts.push(locale.discovering_files_progress(
                    transfer.published_files,
                    transfer.discovered_files,
                ));
            }
        }
        if transfer.state == ReceiveTransferState::Downloading
            && !transfer.external_running
            && transfer.bytes_per_second > 0
        {
            parts.push(Language::format_speed(transfer.bytes_per_second));
            if transfer.discovery_complete && transfer.discovered_bytes > 0 {
                let remaining = transfer
                    .discovered_bytes
                    .saturating_sub(transfer.completed_bytes);
                if let Some(eta) = locale.format_eta(remaining, transfer.bytes_per_second) {
                    parts.push(eta);
                }
            }
        }
        parts.join(" · ")
    }

    pub(crate) fn transfer_error_caption(
        theme: Theme,
        transfer: &ReceiveTransfer,
        locale: Language,
    ) -> Option<Div> {
        let mut lines = Vec::new();
        if let Some(error) = transfer.error.as_ref() {
            lines.push(locale.failure_message(error));
        } else if !transfer.attention.is_empty() {
            lines.push(
                locale
                    .retained_attention_detail(&transfer.attention)
                    .to_owned(),
            );
        } else if transfer.has_source_drift {
            lines.push(locale.text(Text::SourceDriftHint).to_owned());
        }
        if !transfer.item_failures.is_empty() {
            let names: Vec<String> = transfer
                .item_failures
                .iter()
                .take(MAX_ITEM_FAILURE_HINTS)
                .map(|item| Language::safe_display_name(&item.path))
                .collect();
            let mut summary = names.join(", ");
            let extra = transfer
                .item_failures
                .len()
                .saturating_sub(MAX_ITEM_FAILURE_HINTS) as u64
                + transfer.omitted_item_failures;
            if extra > 0 {
                let _ = write!(summary, " (+{extra})");
            }
            lines.push(summary);
        }
        if lines.is_empty() {
            return None;
        }
        Some(
            theme
                .caption(lines.join(" · "))
                .text_color(Tone::Rose.text(theme)),
        )
    }

    fn transfer_details_panel(theme: Theme, transfer: &ReceiveTransfer, locale: Language) -> Div {
        let mut panel = column()
            .gap(px(6.))
            .p(px(12.))
            .rounded(px(12.))
            .bg(theme.inset());
        if let Some(error) = transfer.error.as_ref() {
            panel = panel.child(
                theme
                    .caption(locale.failure_message(error))
                    .text_color(Tone::Rose.text(theme)),
            );
        } else if !transfer.attention.is_empty() {
            panel = panel.child(
                theme
                    .caption(locale.retained_attention_detail(&transfer.attention))
                    .text_color(Tone::Rose.text(theme)),
            );
        }
        if transfer.destination_adjusted {
            panel = panel.child(theme.caption(locale.text(Text::DestinationAdjustedNote)));
        }
        if transfer.name_adjustments_count > 0 {
            panel = panel.child(
                theme.caption(locale.name_adjustments_note(transfer.name_adjustments_count)),
            );
        }
        if transfer.source_omitted_entries > 0 {
            panel = panel
                .child(theme.caption(locale.omitted_entries_note(transfer.source_omitted_entries)));
        }
        for item in &transfer.item_failures {
            let path = if item.path.is_empty() {
                locale.text(Text::UnfinishedDownloadFallback).to_owned()
            } else {
                Language::safe_display_name(&item.path)
            };
            let reason = locale.item_failure_kind_label(&item.kind);
            panel = panel.child(
                theme
                    .caption(format!("{path} · {reason}"))
                    .text_color(Tone::Rose.text(theme)),
            );
        }
        if transfer.omitted_item_failures > 0 {
            panel = panel.child(
                theme
                    .caption(format!("+{}", transfer.omitted_item_failures))
                    .text_color(Tone::Rose.text(theme)),
            );
        }
        let target = transfer.reveal_target();
        if !target.is_empty() {
            panel = panel.child(
                theme
                    .caption(Language::safe_display_name(target))
                    .truncate(),
            );
        }
        panel
    }

    fn preview_transfers_page(&self, theme: Theme, cx: &Context<Self>) -> Div {
        let locale = language(cx);
        let active = self
            .transfers
            .iter()
            .filter(|item| item.state == TransferState::Running)
            .count();
        theme
            .card()
            .p(px(28.))
            .gap(px(24.))
            .child(theme.section_header(
                locale.text(Text::FileTransfers),
                &locale.active_transfers(active),
            ))
            .children(self.transfers.iter().enumerate().map(|(index, transfer)| {
                column()
                    .gap(px(24.))
                    .child(self.preview_transfer_row(theme, index, transfer, cx))
                    .when(index + 1 < self.transfers.len(), |el| {
                        el.child(theme.separator())
                    })
            }))
    }

    fn preview_transfer_row(
        &self,
        theme: Theme,
        index: usize,
        transfer: &Transfer,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        let paused = transfer.state == TransferState::Paused;
        let complete = transfer.state == TransferState::Complete;
        row()
            .gap(px(18.))
            .child(theme.icon_tile(transfer.symbol, transfer.tone, 48.))
            .child(
                column()
                    .flex_1()
                    .min_w_0()
                    .gap(px(12.))
                    .child(
                        row()
                            .justify_between()
                            .gap(px(12.))
                            .child(
                                column()
                                    .gap(px(6.))
                                    .child(theme.heading(transfer.name, 17.))
                                    .child(theme.caption(transfer.detail(locale))),
                            )
                            .child(
                                theme
                                    .label(
                                        format!("{:.0}%", (transfer.progress * 100.).trunc()),
                                        15.,
                                    )
                                    .font_family(FONT)
                                    .text_color(transfer.tone.text(theme)),
                            ),
                    )
                    .child(theme.progress(
                        transfer.progress,
                        if paused { Tone::Neutral } else { transfer.tone },
                    ))
                    .child(
                        row()
                            .justify_between()
                            .child(theme.caption(if complete {
                                locale.text(Text::Complete)
                            } else if paused {
                                locale.text(Text::Paused)
                            } else {
                                locale.text(Text::Transferring)
                            }))
                            .when(
                                self.preview_transfer_details && !paused && !complete,
                                |el| {
                                    el.child(theme.caption(locale.transfer_rate(
                                        transfer.rate_mbps,
                                        transfer.remaining_seconds,
                                    )))
                                },
                            ),
                    ),
            )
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
                .disabled(complete)
                .tooltip(if complete {
                    locale.text(Text::TransferComplete)
                } else if paused {
                    locale.text(Text::ResumeTransfer)
                } else {
                    locale.text(Text::PauseTransfer)
                }),
            )
    }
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
        ReceiveTransferState::Paused | ReceiveTransferState::Cancelled => Tone::Neutral,
        _ if transfer.external_running => Tone::Neutral,
        _ => Tone::Lavender,
    };
    (symbol, tone)
}
