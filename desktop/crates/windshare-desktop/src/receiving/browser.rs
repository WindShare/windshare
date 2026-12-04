use super::state::{content_path_text, file_icon_for_name};
use crate::{
    desktop::Desktop,
    localization::{Language, Text, language},
    model::{Action, Page},
    motion::reveal,
    preferences::DownloadDirectorySettings,
};
use gpui::{Div, FontWeight, Role, div, prelude::*, px};
use windshare_host::{
    ReceiveEntry, ReceiveEntryKind, ReceiveSelection, ReceiveSession, ReceiveSessionState,
    ReceiveTransfer, ReceiveTransferKind, ReceiveTransferState,
};
use windshare_ui::{Button, ButtonStyle, FONT, Icon, Theme, Tone, column, icon, row};

impl Desktop {
    pub(super) fn native_single_file_view(
        &self,
        theme: Theme,
        session: &ReceiveSession,
        entry: &ReceiveEntry,
        inline_transfer: Option<&ReceiveTransfer>,
        cx: &Context<Self>,
    ) -> Div {
        let (symbol, tone) = file_icon_for_name(&entry.name);
        let display_name = Language::safe_display_name(&entry.name);
        let size_label = entry.size.map_or_default(Language::format_bytes);

        column()
            .gap(px(22.))
            .child(Self::native_session_topbar(theme, session, None, cx))
            .child(reveal(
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
                    }),
                "native-single-file",
                cx.reduce_motion(),
            ))
            .child(inline_transfer.map_or_else(
                || self.single_file_download_controls(theme, session, entry, cx),
                |transfer| Self::inline_single_file_transfer(theme, transfer, cx),
            ))
    }

    fn single_file_download_controls(
        &self,
        _theme: Theme,
        session: &ReceiveSession,
        entry: &ReceiveEntry,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        let session_id = session.session_id.clone();
        let canonical = entry.canonical_path.clone();
        let display_name = entry.name.clone();
        let enabled = session.can_download();

        column()
            .items_center()
            .gap(px(16.))
            .child(Self::save_folder_pill("single-save-folder", cx))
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
            )
    }

    fn inline_single_file_transfer(
        theme: Theme,
        transfer: &ReceiveTransfer,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        let fraction = transfer.progress_fraction().unwrap_or(0.0);
        let bar_tone = match transfer.state {
            ReceiveTransferState::Completed => Tone::Mint,
            ReceiveTransferState::Failed => Tone::Rose,
            ReceiveTransferState::Partial => Tone::Peach,
            ReceiveTransferState::Paused | ReceiveTransferState::Cancelled => Tone::Neutral,
            _ => Tone::Lavender,
        };
        let percent = transfer
            .progress_fraction()
            .map(|ratio| format!("{:.0}%", (ratio * 100.0).trunc()));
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
            .child(theme.progress(fraction, bar_tone))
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
            actions = actions.child(
                Button::new("inline-discard", locale.text(Text::DiscardPartial))
                    .icon(Icon::Trash)
                    .style(ButtonStyle::Ghost)
                    .on_press(cx.listener(move |this, (), _, cx| {
                        this.discard_native_receive(&op_id, cx);
                    })),
            );
        }
        actions
    }

    pub(super) fn native_explorer_view(
        &self,
        theme: Theme,
        session: &ReceiveSession,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        let root_title = if session.breadcrumbs.len() <= 1 && session.entries.len() == 1 {
            Language::safe_display_name(&session.entries[0].name)
        } else {
            locale.text(Text::SharedFiles).to_owned()
        };

        column()
            .gap(px(14.))
            .child(Self::native_session_topbar(
                theme,
                session,
                Some(root_title),
                cx,
            ))
            .when(session.breadcrumbs.len() > 1, |col| {
                col.child(Self::explorer_breadcrumbs(theme, session, cx))
            })
            .when_some(session.scan_discovered_entries, |col, count| {
                col.child(
                    row()
                        .gap(px(10.))
                        .px(px(14.))
                        .py(px(10.))
                        .rounded(px(12.))
                        .bg(theme.inset())
                        .child(icon(Icon::Refresh, 15.).text_color(Tone::Lavender.text(theme)))
                        .child(theme.caption(locale.scanning_entries(count))),
                )
            })
            .when_some(session.page_error.as_ref(), |col, error| {
                col.child(Self::explorer_page_error(theme, session, error, cx))
            })
            .child(self.explorer_entry_list(theme, session, cx))
            .when(session.page_index > 0 || session.has_more, |col| {
                col.child(Self::explorer_pagination(theme, session, cx))
            })
            .when(session.omitted_count > 0, |col| {
                col.child(theme.caption(locale.omitted_entries_note(session.omitted_count)))
            })
            .child(self.explorer_footer(theme, session, cx))
    }

    fn native_session_topbar(
        theme: Theme,
        session: &ReceiveSession,
        title: Option<String>,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        let (status_text, status_tone) = match session.state {
            ReceiveSessionState::Connected => (Text::SenderOnline, Tone::Mint),
            ReceiveSessionState::Reconnecting => (Text::Reconnecting, Tone::Peach),
            ReceiveSessionState::Stopped => (Text::ShareEnded, Tone::Neutral),
            _ => (Text::ConnectingSecurely, Tone::Lavender),
        };
        row()
            .justify_between()
            .flex_wrap()
            .gap(px(12.))
            .child(
                row()
                    .gap(px(12.))
                    .flex_wrap()
                    .when_some(title, |el, heading| el.child(theme.heading(heading, 21.)))
                    .child(theme.badge(locale.text(status_text), status_tone))
                    .when_some(session.content_path, |el, path| {
                        let (label, tone) = content_path_text(path);
                        el.child(theme.badge(locale.text(label), tone))
                    }),
            )
            .child(
                Self::button(
                    "receive-another-link",
                    locale.text(Text::AnotherLink),
                    Icon::Link,
                    ButtonStyle::Ghost,
                    Action::ResetReceive,
                    cx,
                )
                .compact(),
            )
    }

    fn explorer_breadcrumbs(theme: Theme, session: &ReceiveSession, cx: &Context<Self>) -> Div {
        let locale = language(cx);
        let last_idx = session.breadcrumbs.len().saturating_sub(1);
        row()
            .flex_wrap()
            .gap(px(4.))
            .children(
                session
                    .breadcrumbs
                    .iter()
                    .enumerate()
                    .map(|(index, crumb)| {
                        let label = if index == 0 || crumb.name.is_empty() {
                            locale.text(Text::SharedFiles).to_owned()
                        } else {
                            Language::safe_display_name(&crumb.name)
                        };
                        let current = index == last_idx;
                        let session_id = session.session_id.clone();
                        row()
                            .gap(px(4.))
                            .when(index > 0, |el| {
                                el.child(icon(Icon::Chevron, 14.).text_color(theme.muted_text()))
                            })
                            .child(
                                Button::new(("crumb", index), label)
                                    .compact()
                                    .style(ButtonStyle::Ghost)
                                    .disabled(current || session.loading_page)
                                    .on_press(cx.listener(move |this, (), _, cx| {
                                        this.browse_native_breadcrumb(
                                            session_id.clone(),
                                            index,
                                            cx,
                                        );
                                    })),
                            )
                    }),
            )
    }

    fn explorer_page_error(
        theme: Theme,
        session: &ReceiveSession,
        error: &windshare_host::Failure,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        let session_id = session.session_id.clone();
        let page_index = session.page_index;
        row()
            .justify_between()
            .gap(px(12.))
            .px(px(14.))
            .py(px(10.))
            .rounded(px(12.))
            .bg(Tone::Rose.surface(theme))
            .child(
                theme
                    .label(
                        format!(
                            "{} {}",
                            locale.text(Text::DirectoryLoadFailed),
                            locale.failure_message(error)
                        ),
                        14.,
                    )
                    .text_color(Tone::Rose.text(theme))
                    .flex_1(),
            )
            .child(
                Button::new("retry-browse-page", locale.text(Text::Retry))
                    .icon(Icon::Refresh)
                    .style(ButtonStyle::Secondary)
                    .compact()
                    .on_press(cx.listener(move |this, (), _, cx| {
                        this.browse_native_page(session_id.clone(), page_index, true, cx);
                    })),
            )
    }

    fn explorer_entry_list(
        &self,
        theme: Theme,
        session: &ReceiveSession,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        if session.entries.is_empty() {
            let label = if session.loading_page {
                locale.text(Text::OpeningShare)
            } else {
                locale.text(Text::EmptyFolder)
            };
            return column()
                .items_center()
                .justify_center()
                .py(px(40.))
                .border_t_1()
                .border_color(theme.border())
                .child(theme.caption(label));
        }

        column().children(
            session
                .entries
                .iter()
                .enumerate()
                .map(|(index, entry)| self.explorer_entry_row(theme, session, index, entry, cx)),
        )
    }

    fn explorer_entry_row(
        &self,
        theme: Theme,
        session: &ReceiveSession,
        index: usize,
        entry: &ReceiveEntry,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        let is_dir = entry.kind == ReceiveEntryKind::Directory;
        let selected = self.receive_ui.is_selected(&entry.canonical_path);
        let (symbol, tone) = if is_dir {
            (Icon::Folder, Tone::Peach)
        } else {
            file_icon_for_name(&entry.name)
        };
        let display_name = Language::safe_display_name(&entry.name);
        let size_label = entry.size.map(Language::format_bytes);

        let toggle_path = entry.canonical_path.clone();
        let checkbox = div()
            .id(("rx-check", index))
            .role(Role::CheckBox)
            .aria_selected(selected)
            .flex()
            .items_center()
            .justify_center()
            .size(px(20.))
            .rounded(px(6.))
            .border_1()
            .border_color(if selected {
                Tone::Lavender.accent(theme)
            } else {
                theme.border()
            })
            .bg(if selected {
                Tone::Lavender.accent(theme)
            } else {
                theme.surface()
            })
            .cursor_pointer()
            .when(selected, |el| {
                el.child(icon(Icon::Check, 13.).text_color(theme.surface()))
            })
            .on_click(cx.listener(move |this, _, _, cx| {
                cx.stop_propagation();
                this.receive_ui.toggle_path(&toggle_path);
                cx.notify();
            }));

        let session_id_open = session.session_id.clone();
        let dir_id = entry.node_id.clone();
        let dir_name = entry.name.clone();
        let middle = row()
            .id(("rx-entry", index))
            .flex_1()
            .min_w_0()
            .gap(px(12.))
            .py(px(4.))
            .when(is_dir && !session.loading_page, |el| {
                el.cursor_pointer()
                    .on_click(cx.listener(move |this, _, _, cx| {
                        this.browse_native_directory(
                            session_id_open.clone(),
                            dir_id.clone(),
                            dir_name.clone(),
                            cx,
                        );
                    }))
            })
            .child(theme.icon_tile(symbol, tone, 34.))
            .child(
                theme
                    .label(display_name, 15.)
                    .font_weight(if is_dir {
                        FontWeight::MEDIUM
                    } else {
                        FontWeight::NORMAL
                    })
                    .flex_1()
                    .min_w_0()
                    .truncate(),
            )
            .when_some(size_label, |el, size| el.child(theme.caption(size)))
            .when(is_dir, |el| {
                el.child(icon(Icon::Chevron, 16.).text_color(theme.muted_text()))
            });

        let session_id_dl = session.session_id.clone();
        let quick_path = entry.canonical_path.clone();
        let quick_name = entry.name.clone();
        let can_download = session.can_download();

        row()
            .gap(px(12.))
            .px(px(8.))
            .py(px(8.))
            .rounded(px(10.))
            .border_t_1()
            .border_color(theme.border())
            .hover(|style| style.bg(theme.inset()))
            .child(checkbox)
            .child(middle)
            .when(!is_dir, |el| {
                el.child(
                    Button::new(("rx-quick-dl", index), "")
                        .icon(Icon::Download)
                        .style(ButtonStyle::Ghost)
                        .compact()
                        .disabled(!can_download)
                        .tooltip(locale.text(Text::DownloadFile))
                        .on_press(cx.listener(move |this, (), _, cx| {
                            this.start_native_receive_download(
                                session_id_dl.clone(),
                                ReceiveSelection::Paths(vec![quick_path.clone()]),
                                Some(quick_name.clone()),
                                Some(ReceiveTransferKind::File),
                                false,
                                cx,
                            );
                        })),
                )
            })
    }

    fn explorer_pagination(theme: Theme, session: &ReceiveSession, cx: &Context<Self>) -> Div {
        let locale = language(cx);
        let prev_session = session.session_id.clone();
        let next_session = session.session_id.clone();
        let prev_page = session.page_index.saturating_sub(1);
        let next_page = session.page_index + 1;

        row()
            .justify_between()
            .gap(px(12.))
            .pt(px(4.))
            .child(
                Button::new("rx-prev-page", locale.text(Text::PreviousPage))
                    .icon(Icon::ArrowLeft)
                    .style(ButtonStyle::Ghost)
                    .compact()
                    .disabled(session.page_index == 0 || session.loading_page)
                    .on_press(cx.listener(move |this, (), _, cx| {
                        this.browse_native_page(prev_session.clone(), prev_page, false, cx);
                    })),
            )
            .child(theme.caption(locale.page_label(session.page_index)))
            .child(
                Button::new("rx-next-page", locale.text(Text::NextPage))
                    .icon(Icon::Arrow)
                    .style(ButtonStyle::Ghost)
                    .compact()
                    .disabled(!session.has_more || session.loading_page)
                    .on_press(cx.listener(move |this, (), _, cx| {
                        this.browse_native_page(next_session.clone(), next_page, false, cx);
                    })),
            )
    }

    fn explorer_footer(&self, theme: Theme, session: &ReceiveSession, cx: &Context<Self>) -> Div {
        let locale = language(cx);
        let selected_count = self.receive_ui.selected_count();
        let session_id = session.session_id.clone();
        let can_download = session.can_download();

        let primary_label = if selected_count > 0 {
            locale.receive_selected(selected_count)
        } else {
            locale.text(Text::ReceiveAll).to_owned()
        };

        row()
            .justify_between()
            .flex_wrap()
            .gap(px(12.))
            .pt(px(14.))
            .border_t_1()
            .border_color(theme.border())
            .child(Self::save_folder_pill("explorer-save-folder", cx))
            .child(
                row()
                    .gap(px(10.))
                    .when(selected_count > 0, |el| {
                        el.child(
                            Button::new("clear-rx-selection", locale.text(Text::ClearSelection))
                                .style(ButtonStyle::Ghost)
                                .compact()
                                .on_press(cx.listener(|this, (), _, cx| {
                                    this.receive_ui.clear_selection();
                                    cx.notify();
                                })),
                        )
                    })
                    .child(
                        Button::new("receive-primary-action", primary_label)
                            .icon(Icon::Download)
                            .style(ButtonStyle::Primary)
                            .large()
                            .disabled(!can_download)
                            .focus_handle(&self.primary_focus)
                            .on_press(cx.listener(move |this, (), _, cx| {
                                this.download_explorer_selection(session_id.clone(), cx);
                            })),
                    ),
            )
    }

    pub(super) fn save_folder_pill(id: &'static str, cx: &Context<Self>) -> Button {
        let locale = language(cx);
        let folder = cx.global::<DownloadDirectorySettings>().display_name();
        Self::button(
            id,
            locale.save_to_folder(&folder),
            Icon::Folder,
            ButtonStyle::Secondary,
            Action::ChooseSaveDirectory,
            cx,
        )
        .compact()
        .tooltip(locale.text(Text::ChooseSaveFolder))
    }
}
