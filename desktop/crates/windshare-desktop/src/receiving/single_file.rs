use super::{
    preview_controller::{ActiveReceivePreview, PreviewContent},
    preview_model::file_preview_capability,
    state::{PendingResumeTarget, file_icon_for_name},
    transfer_dock::matching_resumable_transfers,
};
use crate::{
    desktop::Desktop,
    layout::FlowLayout,
    localization::{Language, Text, language},
    model::{Action, Page},
    motion::reveal,
    transfers::{discard_action_tooltip, should_promote_retry_cleanup},
};
use gpui::{Div, FocusHandle, prelude::*, px};
use std::{fmt::Write as _, time::Instant};
use windshare_host::{
    Model, ReceiveEntry, ReceivePreviewMode, ReceiveRecoveryIntent, ReceiveSelection,
    ReceiveSession, ReceiveSessionState, ReceiveTransfer, ReceiveTransferKind,
    ReceiveTransferState,
};
use windshare_ui::{
    Button, ButtonStyle, FONT, Icon, Theme, Tone, column, icon, row, tabular_figures,
};

impl Desktop {
    pub(super) fn pending_resume_mismatch(
        &self,
        session: &ReceiveSession,
    ) -> Option<&PendingResumeTarget> {
        let target = self.receive_ui.pending_resume.as_ref()?;
        (session.state == ReceiveSessionState::Connected
            && !session.share_instance.is_empty()
            && !target.share_instance.is_empty()
            && session.share_instance != target.share_instance)
            .then_some(target)
    }

    pub(super) fn resume_mismatch_banner(
        theme: Theme,
        target: &PendingResumeTarget,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        let message = locale.resume_mismatch_notice(&target.name);
        row()
            .justify_between()
            .gap(px(10.))
            .pl(px(14.))
            .pr(px(6.))
            .py(px(6.))
            .rounded(px(12.))
            .bg(Tone::Peach.surface(theme))
            .child(
                row()
                    .gap(px(8.))
                    .flex_1()
                    .min_w_0()
                    .child(icon(Icon::Alert, 15.).text_color(Tone::Peach.text(theme)))
                    .child(
                        theme
                            .label(message, 14.)
                            .text_color(Tone::Peach.text(theme))
                            .flex_1()
                            .min_w_0(),
                    ),
            )
            .child(
                Button::new("dismiss-resume-mismatch", "")
                    .icon(Icon::Close)
                    .style(ButtonStyle::Quiet)
                    .compact()
                    .tooltip(locale.text(Text::Dismiss))
                    .on_press(cx.listener(|this, (), _, cx| {
                        this.receive_ui.clear_pending_resume();
                        cx.notify();
                    })),
            )
    }

    pub(super) fn retained_resume_banner(
        theme: Theme,
        transfers: &[&ReceiveTransfer],
        inline: bool,
        highlighted: bool,
        resume_focus: Option<&FocusHandle>,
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
        let mut resume_btn =
            Button::new("resume-retained-stage", locale.text(Text::ResumeDownload))
                .icon(Icon::Play)
                .style(ButtonStyle::Primary)
                .compact()
                .on_press(cx.listener(move |this, (), _, cx| {
                    this.resume_retained_from_stage(&op_id, inline, cx);
                }));
        if let Some(handle) = resume_focus {
            resume_btn = resume_btn.focus_handle(handle);
        }
        Some(
            row()
                .justify_between()
                .flex_wrap()
                .gap(px(12.))
                .px(px(16.))
                .py(px(12.))
                .rounded(px(14.))
                .bg(Tone::Lavender.surface(theme))
                .when(highlighted, |el| {
                    el.border_1().border_color(Tone::Lavender.accent(theme))
                })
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
                        .child(resume_btn),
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
        let preferred_op = self
            .receive_ui
            .pending_resume
            .as_ref()
            .map(|target| target.operation_id.as_str());
        let active_preview = self.receive_ui.active_preview().filter(|preview| {
            preview.is_inline() && preview.matches_file(&session.session_id, &entry.node_id)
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
        let preview_source_changed =
            active_preview.is_some_and(ActiveReceivePreview::is_source_changed);
        let source_changed = preview_source_changed || session.single_file_source_changed;
        let retained = if inline_transfer.is_none() && !source_changed {
            matching_resumable_transfers(model, session, preferred_op, |_| false)
        } else {
            Vec::new()
        };
        let guided_match = preferred_op
            .is_some_and(|op| retained.first().is_some_and(|item| item.operation_id == op));
        let mismatch = self.pending_resume_mismatch(session);
        let can_manual_preview = active_preview.is_none()
            && !source_changed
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
                .child(self.inline_single_file_preview(theme, session, entry, preview, layout, cx))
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
                    col.child(
                        self.inline_single_file_preview(theme, session, entry, preview, layout, cx),
                    )
                })
        };

        let show_reconnecting = session.state == ReceiveSessionState::Reconnecting
            && !inline_transfer
                .is_some_and(|transfer| transfer.state == ReceiveTransferState::Reconnecting);
        let show_stopped = session.state == ReceiveSessionState::Stopped
            && inline_transfer.is_none_or(|transfer| {
                transfer.state != ReceiveTransferState::Completed
                    && transfer.error.is_none()
                    && !transfer.has_output_cleanup_error()
            });

        column()
            .gap(px(if showing_media_stage { 14. } else { 22. }))
            .child(Self::native_session_topbar(theme, session, None, cx))
            .when(show_reconnecting, |col| {
                col.child(Self::session_reconnecting_banner(theme, cx))
            })
            .when(show_stopped, |col| {
                col.child(Self::session_stopped_banner(theme, cx))
            })
            .when_some(mismatch, |col, target| {
                col.child(Self::resume_mismatch_banner(theme, target, cx))
            })
            .when_some(
                Self::retained_resume_banner(
                    theme,
                    &retained,
                    true,
                    guided_match,
                    guided_match.then_some(&self.receive_ui.resume_focus),
                    cx,
                ),
                gpui::ParentElement::child,
            )
            .child(reveal(hero, "native-single-file", cx.reduce_motion()))
            .child(inline_transfer.map_or_else(
                || {
                    if source_changed {
                        let show_notice = !preview_source_changed && !show_stopped;
                        return Self::single_file_needs_new_link_controls(theme, show_notice, cx);
                    }
                    self.single_file_download_controls(
                        theme,
                        session,
                        entry,
                        can_manual_preview,
                        showing_media_stage,
                        cx,
                    )
                },
                |transfer| self.inline_single_file_transfer(theme, transfer, cx),
            ))
    }

    fn single_file_needs_new_link_controls(
        theme: Theme,
        show_notice: bool,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        column()
            .w_full()
            .items_center()
            .gap(px(14.))
            .when(show_notice, |col| {
                col.child(
                    row()
                        .w_full()
                        .max_w(px(520.))
                        .gap(px(8.))
                        .px(px(14.))
                        .py(px(10.))
                        .rounded(px(12.))
                        .bg(Tone::Peach.surface(theme))
                        .child(icon(Icon::Alert, 15.).text_color(Tone::Peach.text(theme)))
                        .child(
                            theme
                                .label(locale.text(Text::PreviewRevisionChangedError), 14.)
                                .text_color(Tone::Peach.text(theme))
                                .flex_1()
                                .min_w_0(),
                        ),
                )
            })
            .child(
                row().justify_center().pt(px(4.)).child(
                    Button::new(
                        "single-preview-open-another-link",
                        locale.text(Text::AnotherLink),
                    )
                    .icon(Icon::Link)
                    .style(ButtonStyle::Secondary)
                    .large()
                    .on_press(cx.listener(|this, (), window, cx| {
                        this.reset_native_receive(window, cx);
                    })),
                ),
            )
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
            .child(Self::save_folder_picker("single-save-folder", cx))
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
                            .on_press(cx.listener(move |this, (), window, cx| {
                                this.start_native_receive_download(
                                    session_id.clone(),
                                    ReceiveSelection::Paths(vec![canonical.clone()]),
                                    Some(display_name.clone()),
                                    Some(ReceiveTransferKind::File),
                                    true,
                                    window,
                                    cx,
                                );
                            })),
                    ),
            )
    }

    fn inline_single_file_transfer(
        &self,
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
            ReceiveTransferState::Paused if transfer.is_fault_paused() => Tone::Peach,
            ReceiveTransferState::Paused | ReceiveTransferState::Cancelled => Tone::Neutral,
            _ => Tone::Lavender,
        };
        let percent = fraction.map(|ratio| format!("{:.0}%", (ratio * 100.0).trunc()));
        let motion = self.receive_ui.transfer_motion.progress_motion(transfer);
        let show_eta = self
            .receive_ui
            .transfer_motion
            .should_show_eta(transfer, Instant::now());
        let metrics = Self::transfer_metrics_summary(transfer, locale, show_eta);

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
                                .font_features(tabular_figures())
                                .text_color(bar_tone.text(theme)),
                        )
                    }),
            )
            .when_some(motion, |col, bar_motion| {
                col.child(theme.smooth_progress(bar_motion, bar_tone, cx.reduce_motion()))
            })
            .when(!metrics.is_empty(), |col| {
                col.child(theme.caption(metrics).font_features(tabular_figures()))
            })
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
        if transfer.can_reveal_output() {
            actions = actions.child(
                Button::new("inline-open-folder", locale.text(Text::OpenFolder))
                    .icon(Icon::Folder)
                    .style(ButtonStyle::Secondary)
                    .on_press(cx.listener(move |this, (), _, cx| {
                        this.reveal_received_path(&target, cx);
                    })),
            );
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
        match transfer.recovery_intent() {
            ReceiveRecoveryIntent::None | ReceiveRecoveryIntent::OpenLink => {}
            ReceiveRecoveryIntent::Resume => {
                let resume_id = op_id.clone();
                actions = actions.child(
                    Button::new("inline-resume", locale.text(Text::Resume))
                        .icon(Icon::Play)
                        .style(ButtonStyle::Primary)
                        .on_press(cx.listener(move |this, (), _, cx| {
                            this.resume_native_receive(&resume_id, cx);
                        })),
                );
            }
            ReceiveRecoveryIntent::Retry => {
                let resume_id = op_id.clone();
                actions = actions.child(
                    Button::new("inline-resume", locale.text(Text::Retry))
                        .icon(Icon::Play)
                        .style(ButtonStyle::Primary)
                        .on_press(cx.listener(move |this, (), _, cx| {
                            this.resume_native_receive(&resume_id, cx);
                        })),
                );
            }
            ReceiveRecoveryIntent::Redownload => {
                let redl_id = op_id.clone();
                actions = actions.child(
                    Button::new("inline-redownload", locale.text(Text::Redownload))
                        .icon(Icon::Refresh)
                        .style(ButtonStyle::Primary)
                        .on_press(cx.listener(move |this, (), window, cx| {
                            this.confirm_redownload_native_receive(&redl_id, window, cx);
                        })),
                );
            }
            ReceiveRecoveryIntent::RetryOrRedownload => {
                let resume_id = op_id.clone();
                let redl_id = op_id.clone();
                actions = actions
                    .child(
                        Button::new("inline-resume", locale.text(Text::Retry))
                            .icon(Icon::Play)
                            .style(ButtonStyle::Primary)
                            .on_press(cx.listener(move |this, (), _, cx| {
                                this.resume_native_receive(&resume_id, cx);
                            })),
                    )
                    .child(
                        Button::new("inline-redownload", locale.text(Text::Redownload))
                            .icon(Icon::Refresh)
                            .style(ButtonStyle::Secondary)
                            .on_press(cx.listener(move |this, (), window, cx| {
                                this.confirm_redownload_native_receive(&redl_id, window, cx);
                            })),
                    );
            }
            ReceiveRecoveryIntent::RedownloadOrRetry => {
                let redl_id = op_id.clone();
                let retry_id = op_id.clone();
                actions = actions
                    .child(
                        Button::new("inline-redownload", locale.text(Text::Redownload))
                            .icon(Icon::Refresh)
                            .style(ButtonStyle::Primary)
                            .on_press(cx.listener(move |this, (), window, cx| {
                                this.confirm_redownload_native_receive(&redl_id, window, cx);
                            })),
                    )
                    .child(
                        Button::new("inline-resume", locale.text(Text::Retry))
                            .icon(Icon::Play)
                            .style(ButtonStyle::Secondary)
                            .on_press(cx.listener(move |this, (), _, cx| {
                                this.resume_native_receive(&retry_id, cx);
                            })),
                    );
            }
        }
        // In single-file mode the sole file is the entire share, so once this
        // transfer can no longer continue on the link, opening another link is
        // the only recovery path (unlike multi-file Explorer where sibling items remain usable).
        if transfer.continuation.cannot_continue_on_link() {
            actions = actions.child(
                Button::new("inline-open-another-link", locale.text(Text::AnotherLink))
                    .icon(Icon::Link)
                    .style(ButtonStyle::Secondary)
                    .on_press(cx.listener(|this, (), window, cx| {
                        this.reset_native_receive(window, cx);
                    })),
            );
        }
        if transfer.can_discard {
            let confirm = transfer.has_reusable_progress();
            let tip = discard_action_tooltip(transfer);
            let (icon_kind, style) = if should_promote_retry_cleanup(transfer) {
                (Icon::Refresh, ButtonStyle::Secondary)
            } else {
                (Icon::Trash, ButtonStyle::Ghost)
            };
            actions = actions.child(
                Button::new("inline-discard", locale.text(tip))
                    .icon(icon_kind)
                    .style(style)
                    .on_press(cx.listener(move |this, (), window, cx| {
                        this.confirm_discard_native_receive(&op_id, confirm, window, cx);
                    })),
            );
        } else if transfer.can_dismiss {
            actions = actions.child(
                Button::new("inline-dismiss", locale.text(Text::Dismiss))
                    .icon(Icon::Close)
                    .style(ButtonStyle::Ghost)
                    .on_press(cx.listener(move |this, (), _, cx| {
                        this.dismiss_native_receive(&op_id, cx);
                    })),
            );
        }
        actions
    }
}
