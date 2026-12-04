use super::{
    preview_controller::PreviewContent, preview_model::file_preview_capability,
    state::file_icon_for_name,
};
use crate::{
    desktop::Desktop,
    layout::FlowLayout,
    localization::{Language, Text, language},
    model::{Action, Page},
    motion::reveal,
};
use gpui::{Div, prelude::*, px};
use std::fmt::Write as _;
use windshare_host::{
    Model, ReceiveEntry, ReceivePreviewMode, ReceiveSelection, ReceiveSession, ReceiveTransfer,
    ReceiveTransferKind, ReceiveTransferState,
};
use windshare_ui::{Button, ButtonStyle, FONT, Icon, Theme, Tone, column, icon, row};

impl Desktop {
    pub(super) fn matching_resumable_transfers<'a>(
        model: &'a Model,
        session: &ReceiveSession,
    ) -> Vec<&'a ReceiveTransfer> {
        Self::matching_resumable_transfers_excluding(model, session, &[])
    }

    pub(super) fn matching_resumable_transfers_excluding<'a>(
        model: &'a Model,
        session: &ReceiveSession,
        excluded_operation_ids: &[&str],
    ) -> Vec<&'a ReceiveTransfer> {
        if session.share_instance.is_empty() {
            return Vec::new();
        }
        let mut matched: Vec<&'a ReceiveTransfer> = model
            .receives
            .iter()
            .filter(|transfer| {
                !transfer.is_active()
                    && transfer.can_resume
                    && transfer.share_instance == session.share_instance
                    && !excluded_operation_ids.contains(&transfer.operation_id.as_str())
            })
            .collect();
        matched.sort_by(|left, right| {
            right
                .completed_bytes
                .cmp(&left.completed_bytes)
                .then_with(|| right.created_at_ms.cmp(&left.created_at_ms))
        });
        matched
    }

    pub(super) fn retained_resume_banner(
        theme: Theme,
        transfers: &[&ReceiveTransfer],
        inline: bool,
        cx: &Context<Self>,
    ) -> Option<Div> {
        let first = transfers.first().copied()?;
        let locale = language(cx);
        let extra = transfers.len().saturating_sub(1);
        let name = if first.name.is_empty() {
            locale.text(Text::UnfinishedDownloadFallback).to_owned()
        } else {
            Language::safe_display_name(&first.name)
        };
        let saved = if first.completed_bytes > 0 {
            Some(locale.saved_bytes_label(first.completed_bytes))
        } else {
            None
        };
        let op_id = first.operation_id.clone();
        let mut subtitle = match saved {
            Some(saved_text) => format!("{name} · {saved_text}"),
            None => name,
        };
        if extra > 0 {
            let _ = write!(subtitle, " (+{extra})");
        }
        let heading = locale.unfinished_downloads_found(transfers.len());
        Some(
            row()
                .justify_between()
                .flex_wrap()
                .gap(px(12.))
                .px(px(16.))
                .py(px(12.))
                .rounded(px(14.))
                .bg(Tone::Lavender.surface(theme))
                .child(
                    row()
                        .gap(px(10.))
                        .flex_1()
                        .min_w_0()
                        .child(icon(Icon::Play, 16.).text_color(Tone::Lavender.text(theme)))
                        .child(
                            column()
                                .flex_1()
                                .min_w_0()
                                .gap(px(2.))
                                .child(
                                    theme
                                        .label(heading, 14.)
                                        .text_color(Tone::Lavender.text(theme)),
                                )
                                .child(theme.caption(subtitle).truncate()),
                        ),
                )
                .child(
                    row()
                        .gap(px(8.))
                        .when(extra > 0, |el| {
                            el.child(
                                Self::button(
                                    "view-all-retained-stage",
                                    locale.text(Text::ViewAll),
                                    Icon::Activity,
                                    ButtonStyle::Ghost,
                                    Action::Navigate(Page::Transfers),
                                    cx,
                                )
                                .compact(),
                            )
                        })
                        .child(
                            Button::new("resume-retained-stage", locale.text(Text::ResumeDownload))
                                .icon(Icon::Play)
                                .style(ButtonStyle::Primary)
                                .compact()
                                .on_press(cx.listener(move |this, (), _, cx| {
                                    this.resume_retained_from_stage(&op_id, inline, cx);
                                })),
                        ),
                ),
        )
    }

    #[allow(clippy::too_many_arguments)]
    pub(super) fn native_single_file_view(
        &self,
        theme: Theme,
        model: &Model,
        session: &ReceiveSession,
        entry: &ReceiveEntry,
        inline_transfer: Option<&ReceiveTransfer>,
        layout: FlowLayout,
        cx: &Context<Self>,
    ) -> Div {
        let (symbol, tone) = file_icon_for_name(&entry.name);
        let display_name = Language::safe_display_name(&entry.name);
        let size_label = entry.size.map_or_default(Language::format_bytes);
        let retained = if inline_transfer.is_none() {
            Self::matching_resumable_transfers(model, session)
        } else {
            Vec::new()
        };
        let active_preview = self.receive_ui.active_preview.as_ref().filter(|preview| {
            preview.inline && preview.matches_file(&session.session_id, &entry.node_id)
        });
        let showing_media_stage = active_preview.is_some_and(|preview| {
            matches!(
                preview.content,
                PreviewContent::Image { .. }
                    | PreviewContent::Text { .. }
                    | PreviewContent::Failed { .. }
                    | PreviewContent::Loading { automatic: false }
            )
        });
        let can_manual_preview = active_preview.is_none()
            && session.can_download()
            && file_preview_capability(&entry.name, entry.size).is_supported();

        let hero = if let Some(preview) = active_preview.filter(|_| showing_media_stage) {
            column()
                .items_center()
                .gap(px(10.))
                .py(px(2.))
                .child(
                    theme
                        .heading(display_name, 21.)
                        .text_center()
                        .max_w(px(620.)),
                )
                .child(Self::inline_single_file_preview(
                    theme, session, entry, preview, layout, cx,
                ))
        } else {
            column()
                .items_center()
                .gap(px(16.))
                .py(px(12.))
                .child(theme.icon_tile(symbol, tone, 64.))
                .child(
                    theme
                        .heading(display_name, 24.)
                        .text_center()
                        .max_w(px(620.)),
                )
                .when(!size_label.is_empty(), |col| {
                    col.child(theme.caption(size_label))
                })
                .when_some(active_preview, |col, preview| {
                    col.child(Self::inline_single_file_preview(
                        theme, session, entry, preview, layout, cx,
                    ))
                })
        };

        column()
            .gap(px(if showing_media_stage { 14. } else { 22. }))
            .child(Self::native_session_topbar(theme, session, None, false, cx))
            .when_some(
                Self::retained_resume_banner(theme, &retained, true, cx),
                gpui::ParentElement::child,
            )
            .child(reveal(hero, "native-single-file", cx.reduce_motion()))
            .child(inline_transfer.map_or_else(
                || {
                    self.single_file_download_controls(
                        theme,
                        session,
                        entry,
                        can_manual_preview,
                        showing_media_stage,
                        cx,
                    )
                },
                |transfer| Self::inline_single_file_transfer(theme, transfer, cx),
            ))
    }

    fn single_file_download_controls(
        &self,
        _theme: Theme,
        session: &ReceiveSession,
        entry: &ReceiveEntry,
        can_manual_preview: bool,
        compact_stack: bool,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        let session_id = session.session_id.clone();
        let preview_session_id = session.session_id.clone();
        let preview_entry = entry.clone();
        let canonical = entry.canonical_path.clone();
        let display_name = entry.name.clone();
        let enabled = session.can_download();

        column()
            .items_center()
            .gap(px(if compact_stack { 10. } else { 16. }))
            .child(Self::save_folder_pill("single-save-folder", cx))
            .child(
                row()
                    .justify_center()
                    .flex_wrap()
                    .gap(px(10.))
                    .when(can_manual_preview, |el| {
                        el.child(
                            Button::new("preview-single-file", locale.text(Text::Preview))
                                .icon(Icon::Eye)
                                .style(ButtonStyle::Secondary)
                                .large()
                                .on_press(cx.listener(move |this, (), window, cx| {
                                    this.start_single_file_preview(
                                        preview_session_id.clone(),
                                        &preview_entry,
                                        ReceivePreviewMode::Manual,
                                        window,
                                        cx,
                                    );
                                })),
                        )
                    })
                    .child(
                        Button::new("receive-single-file", locale.text(Text::ReceiveFile))
                            .icon(Icon::Download)
                            .style(ButtonStyle::Primary)
                            .large()
                            .disabled(!enabled)
                            .focus_handle(&self.primary_focus)
                            .on_press(cx.listener(move |this, (), _, cx| {
                                this.start_native_receive_download(
                                    session_id.clone(),
                                    ReceiveSelection::Paths(vec![canonical.clone()]),
                                    Some(display_name.clone()),
                                    Some(ReceiveTransferKind::File),
                                    true,
                                    cx,
                                );
                            })),
                    ),
            )
    }

    fn inline_single_file_transfer(
        theme: Theme,
        transfer: &ReceiveTransfer,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        let fraction = transfer.progress_fraction();
        let bar_tone = match transfer.state {
            ReceiveTransferState::Completed => Tone::Mint,
            ReceiveTransferState::Failed => Tone::Rose,
            ReceiveTransferState::Partial | ReceiveTransferState::Reconnecting => Tone::Peach,
            ReceiveTransferState::Paused | ReceiveTransferState::Cancelled => Tone::Neutral,
            _ => Tone::Lavender,
        };
        let percent = fraction.map(|ratio| format!("{:.0}%", (ratio * 100.0).trunc()));
        let show_indeterminate = fraction.is_none() && transfer.is_active();
        let metrics = Self::transfer_metrics_summary(transfer, locale);

        column()
            .w_full()
            .max_w(px(520.))
            .mx_auto()
            .gap(px(14.))
            .child(
                row()
                    .justify_between()
                    .gap(px(12.))
                    .child(Self::transfer_status_and_route(theme, transfer, locale))
                    .when_some(percent, |el, pct| {
                        el.child(
                            theme
                                .label(pct, 15.)
                                .font_family(FONT)
                                .text_color(bar_tone.text(theme)),
                        )
                    }),
            )
            .when_some(fraction, |col, ratio| {
                col.child(theme.progress(ratio, bar_tone))
            })
            .when(show_indeterminate, |col| {
                col.child(theme.indeterminate_progress(bar_tone, cx.reduce_motion()))
            })
            .when(!metrics.is_empty(), |col| col.child(theme.caption(metrics)))
            .when_some(
                Self::transfer_error_caption(theme, transfer, locale),
                gpui::ParentElement::child,
            )
            .child(Self::inline_transfer_actions(transfer, cx))
    }

    fn inline_transfer_actions(transfer: &ReceiveTransfer, cx: &Context<Self>) -> Div {
        let locale = language(cx);
        let op_id = transfer.operation_id.clone();
        let target = transfer.reveal_target().to_owned();
        let mut actions = row().justify_center().flex_wrap().gap(px(10.)).pt(px(4.));

        if transfer.state == ReceiveTransferState::Completed {
            actions = actions
                .child(
                    Button::new("inline-open-folder", locale.text(Text::OpenFolder))
                        .icon(Icon::Folder)
                        .style(ButtonStyle::Primary)
                        .large()
                        .on_press(cx.listener(move |this, (), _, cx| {
                            this.reveal_received_path(&target, cx);
                        })),
                )
                .child(Self::button(
                    "inline-view-transfers",
                    locale.text(Text::ViewTransfers),
                    Icon::Activity,
                    ButtonStyle::Ghost,
                    Action::Navigate(Page::Transfers),
                    cx,
                ));
            return actions;
        }
        if transfer.can_pause {
            let pause_id = op_id.clone();
            actions = actions.child(
                Button::new("inline-pause", locale.text(Text::Pause))
                    .icon(Icon::Pause)
                    .style(ButtonStyle::Secondary)
                    .on_press(cx.listener(move |this, (), _, cx| {
                        this.pause_native_receive(&pause_id, cx);
                    })),
            );
        } else if transfer.state == ReceiveTransferState::Pausing {
            actions = actions.child(
                Button::new("inline-pausing", locale.text(Text::Pausing))
                    .icon(Icon::Pause)
                    .style(ButtonStyle::Secondary)
                    .disabled(true),
            );
        }
        if transfer.can_resume {
            let resume_id = op_id.clone();
            let label = if transfer.state == ReceiveTransferState::Paused {
                Text::Resume
            } else {
                Text::Retry
            };
            actions = actions.child(
                Button::new("inline-resume", locale.text(label))
                    .icon(Icon::Play)
                    .style(ButtonStyle::Primary)
                    .on_press(cx.listener(move |this, (), _, cx| {
                        this.resume_native_receive(&resume_id, cx);
                    })),
            );
        } else if transfer.can_redownload {
            let redl_id = op_id.clone();
            actions = actions.child(
                Button::new("inline-redownload", locale.text(Text::Redownload))
                    .icon(Icon::Refresh)
                    .style(ButtonStyle::Primary)
                    .on_press(cx.listener(move |this, (), _, cx| {
                        this.redownload_native_receive(&redl_id, cx);
                    })),
            );
        }
        if transfer.can_discard {
            let has_saved = transfer.has_saved_partial_data();
            actions = actions.child(
                Button::new("inline-discard", locale.text(Text::DiscardPartial))
                    .icon(Icon::Trash)
                    .style(ButtonStyle::Ghost)
                    .on_press(cx.listener(move |this, (), window, cx| {
                        this.confirm_discard_native_receive(&op_id, has_saved, window, cx);
                    })),
            );
        }
        actions
    }
}
