use super::{
    browser::{ACTION_BUTTON_GAP, ExplorerScope, ICON_ACTION_WIDTH, SIZE_COLUMN_WIDTH},
    preview_model::can_preview_entry,
    state::{
        EntrySelectionState, EntryTransferBadge, LONG_NAME_TOOLTIP_COLUMNS, display_width_columns,
        file_icon_for_name,
    },
};
use crate::{
    desktop::Desktop,
    localization::{Language, Text, language},
};
use gpui::{Div, FontWeight, Role, Stateful, Window, div, prelude::*, px};
use windshare_host::{ReceiveEntry, ReceiveEntryKind, ReceiveSession, ReceiveTransferKind};
use windshare_ui::{
    Button, ButtonStyle, Icon, StatefulHover, Theme, Tone, column, icon, row, text_tooltip,
};

impl Desktop {
    pub(super) fn checkbox_box(theme: Theme, state: EntrySelectionState) -> Div {
        let active = state != EntrySelectionState::Unselected;
        let accent = Tone::Lavender.accent(theme);
        div()
            .flex()
            .items_center()
            .justify_center()
            .size(px(20.))
            .rounded(px(6.))
            .border_1()
            .border_color(if active {
                accent
            } else {
                Tone::Neutral.accent(theme)
            })
            .bg(if active { accent } else { theme.surface() })
            .when(state == EntrySelectionState::Selected, |el| {
                el.child(icon(Icon::Check, 13.).text_color(theme.surface()))
            })
            .when(state == EntrySelectionState::Mixed, |el| {
                el.child(
                    div()
                        .w(px(10.))
                        .h(px(2.))
                        .rounded_full()
                        .bg(theme.surface()),
                )
            })
    }

    pub(super) fn explorer_entry_list(
        &self,
        theme: Theme,
        scope: &ExplorerScope<'_>,
        window: &Window,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        let session = scope.session;
        if session.entries.is_empty() {
            if let Some(loading) = session.browse_loading.as_ref() {
                return column()
                    .flex_1()
                    .min_h_0()
                    .items_center()
                    .justify_center()
                    .gap(px(12.))
                    .py(px(40.))
                    .child(theme.icon_tile(Icon::Folder, Tone::Neutral, 48.))
                    .child(theme.caption(locale.browse_loading_label(loading)))
                    .child(
                        div().w(px(180.)).child(
                            theme.indeterminate_progress(Tone::Lavender, cx.reduce_motion()),
                        ),
                    );
            }
            if let Some(error) = session.page_error.as_ref() {
                let session_id = session.session_id.clone();
                let detail = locale.failure_message(error);
                return column()
                    .flex_1()
                    .min_h_0()
                    .items_center()
                    .justify_center()
                    .gap(px(12.))
                    .px(px(24.))
                    .py(px(40.))
                    .child(theme.icon_tile(Icon::Alert, Tone::Rose, 48.))
                    .child(theme.heading(locale.text(Text::DirectoryLoadFailed), 16.))
                    .when(!detail.is_empty(), |col| {
                        col.child(theme.caption(detail).text_center().max_w(px(420.)))
                    })
                    .child(
                        Button::new("retry-empty-browse-page", locale.text(Text::Retry))
                            .icon(Icon::Refresh)
                            .style(ButtonStyle::Secondary)
                            .compact()
                            .disabled(!session.can_browse())
                            .on_press(cx.listener(move |this, (), _, cx| {
                                this.retry_native_browse(session_id.clone(), cx);
                            })),
                    );
            }
            return column()
                .flex_1()
                .min_h_0()
                .items_center()
                .justify_center()
                .gap(px(12.))
                .py(px(40.))
                .child(theme.icon_tile(Icon::Folder, Tone::Neutral, 48.))
                .child(theme.caption(locale.text(Text::EmptyFolder)));
        }

        let scroll_id = gpui::SharedString::from(format!(
            "rx-list:{}:{}:{}",
            session.session_id, session.current_directory, session.page_index
        ));
        column().flex_1().min_h_0().child(
            column()
                .id(scroll_id)
                .flex_1()
                .min_h_0()
                .overflow_y_scroll()
                .px(px(10.))
                .py(px(8.))
                .gap(px(2.))
                .when(scope.inline_loading.is_some(), |el| el.opacity(0.6))
                .children(session.entries.iter().enumerate().map(|(index, entry)| {
                    self.explorer_entry_row(theme, scope, index, entry, window, cx)
                }))
                .when(session.omitted_count > 0, |col| {
                    col.child(
                        div().px(px(10.)).pt(px(10.)).pb(px(4.)).child(
                            theme.caption(locale.omitted_entries_note(session.omitted_count)),
                        ),
                    )
                }),
        )
    }

    fn explorer_entry_row(
        &self,
        theme: Theme,
        scope: &ExplorerScope<'_>,
        index: usize,
        entry: &ReceiveEntry,
        window: &Window,
        cx: &Context<Self>,
    ) -> Stateful<Div> {
        let locale = language(cx);
        let session = scope.session;
        let ancestry = scope.ancestry;
        let is_dir = entry.kind == ReceiveEntryKind::Directory;
        let selection_state = self.receive_ui.entry_selection_state(entry, ancestry);
        let highlighted = selection_state != EntrySelectionState::Unselected;
        let (symbol, tone) = if is_dir {
            (Icon::Folder, Tone::Peach)
        } else {
            file_icon_for_name(&entry.name)
        };
        let display_name = Language::safe_display_name(&entry.name);
        let size_label = entry.size.map(Language::format_bytes);
        let transfer_badge = self.receive_ui.resolve_entry_transfer_badge(
            scope.model_revision,
            &scope.host_badges,
            &entry.canonical_path,
        );
        let row_badge = transfer_badge.map(|badge| match badge {
            EntryTransferBadge::Downloading => (Text::DownloadingBadge, Tone::Lavender),
            EntryTransferBadge::Paused { .. } => (Text::Paused, Tone::Neutral),
            EntryTransferBadge::NeedsRedownload { .. } => (Text::RedownloadBadge, Tone::Peach),
            EntryTransferBadge::Downloaded { .. } => (Text::DownloadedBadge, Tone::Mint),
        });

        let can_browse = session.can_browse();
        let can_select = session.can_download();
        let checkbox = div()
            .id(("rx-check", index))
            .role(Role::CheckBox)
            .aria_label(display_name.clone())
            .aria_selected(selection_state == EntrySelectionState::Selected)
            .flex_shrink_0()
            .when(can_select, |el| {
                let toggle_entry = entry.clone();
                let toggle_ancestry = ancestry.to_vec();
                el.cursor_pointer()
                    .on_click(cx.listener(move |this, _, _, cx| {
                        cx.stop_propagation();
                        this.receive_ui
                            .toggle_entry(&toggle_entry, &toggle_ancestry);
                        cx.notify();
                    }))
            })
            .when(!can_select, |el| el.opacity(0.45))
            .child(Self::checkbox_box(theme, selection_state));

        let previewable = can_preview_entry(entry) && session.can_download();
        let selecting = !scope.selection_summary.is_empty();
        let middle = row()
            .id(("rx-entry", index))
            .flex_1()
            .min_w_0()
            .gap(px(12.))
            .py(px(2.))
            .when(is_dir && can_browse && !session.is_loading_page(), |el| {
                let session_id_open = session.session_id.clone();
                let dir_id = entry.node_id.clone();
                let dir_name = entry.name.clone();
                el.cursor_pointer()
                    .on_click(cx.listener(move |this, _, window, cx| {
                        this.browse_native_directory(
                            session_id_open.clone(),
                            dir_id.clone(),
                            dir_name.clone(),
                            window,
                            cx,
                        );
                    }))
            })
            .when(!is_dir && previewable && !selecting, |el| {
                // When no batch selection is active, clicking a previewable file
                // opens its lightbox directly; once selection starts, clicking any
                // file row toggles selection so batch picking never triggers modals.
                let preview_session_row = session.session_id.clone();
                let preview_entry_row = entry.clone();
                el.cursor_pointer()
                    .on_click(cx.listener(move |this, _, window, cx| {
                        this.open_receive_preview_lightbox(
                            preview_session_row.clone(),
                            &preview_entry_row,
                            window,
                            cx,
                        );
                    }))
            })
            .when(!is_dir && can_select && (!previewable || selecting), |el| {
                let file_toggle_entry = entry.clone();
                let file_toggle_ancestry = ancestry.to_vec();
                el.cursor_pointer()
                    .on_click(cx.listener(move |this, _, _, cx| {
                        this.receive_ui
                            .toggle_entry(&file_toggle_entry, &file_toggle_ancestry);
                        cx.notify();
                    }))
            })
            .child(theme.icon_tile(symbol, tone, 34.))
            .child(
                row()
                    .flex_1()
                    .min_w_0()
                    .gap(px(6.))
                    .child({
                        let long_name =
                            display_width_columns(&display_name) > LONG_NAME_TOOLTIP_COLUMNS;
                        theme
                            .label(display_name.clone(), 15.)
                            .id(("rx-name", index))
                            .font_weight(if is_dir {
                                FontWeight::MEDIUM
                            } else {
                                FontWeight::NORMAL
                            })
                            .min_w_0()
                            .truncate()
                            .when(long_name, |node| node.tooltip(text_tooltip(display_name)))
                    })
                    .when(is_dir, |el| {
                        el.child(
                            icon(Icon::Chevron, 14.)
                                .text_color(theme.muted_text())
                                .when(!can_browse, |chevron| chevron.opacity(0.4)),
                        )
                    }),
            )
            .when_some(row_badge, |el, (label, badge_tone)| {
                el.child(theme.badge(locale.text(label), badge_tone))
            })
            .child(
                div()
                    .w(px(SIZE_COLUMN_WIDTH))
                    .flex()
                    .justify_end()
                    .flex_shrink_0()
                    .when_some(size_label, |el, size| el.child(theme.caption(size))),
            );

        let actions = row()
            .gap(px(ACTION_BUTTON_GAP))
            .justify_end()
            .flex_shrink_0()
            .when(previewable, |el| {
                let preview_session_btn = session.session_id.clone();
                let preview_entry_btn = entry.clone();
                el.child(
                    Button::new(("rx-preview", index), "")
                        .icon(Icon::Eye)
                        .style(ButtonStyle::Ghost)
                        .compact()
                        .tooltip(locale.text(Text::Preview))
                        .on_press(cx.listener(move |this, (), window, cx| {
                            this.open_receive_preview_lightbox(
                                preview_session_btn.clone(),
                                &preview_entry_btn,
                                window,
                                cx,
                            );
                        })),
                )
            })
            .when(!previewable && scope.has_previewable_entry, |el| {
                el.child(div().w(px(ICON_ACTION_WIDTH)).flex_shrink_0())
            })
            .child(Self::explorer_entry_trailing_action(
                session,
                index,
                entry,
                transfer_badge,
                cx,
            ));

        row()
            .id(("rx-row", index))
            .gap(px(12.))
            .px(px(10.))
            .py(px(6.))
            .rounded(px(10.))
            .when(highlighted, |el| el.bg(Tone::Lavender.surface(theme)))
            // Register hover unconditionally on a stateful row so selection changes
            // never leave stale hover highlights behind.
            .hover_tracked(window, move |style| {
                if highlighted {
                    style.bg(Tone::Lavender.surface(theme))
                } else {
                    style.bg(theme.inset())
                }
            })
            .child(checkbox)
            .child(middle)
            .child(actions)
    }

    fn explorer_entry_trailing_action(
        session: &ReceiveSession,
        index: usize,
        entry: &ReceiveEntry,
        transfer_badge: Option<&EntryTransferBadge>,
        cx: &Context<Self>,
    ) -> Button {
        let locale = language(cx);
        if let Some(EntryTransferBadge::Downloaded { reveal_target }) = transfer_badge {
            let target = reveal_target.clone();
            return Button::new(("rx-reveal-entry", index), "")
                .icon(Icon::Folder)
                .style(ButtonStyle::Ghost)
                .compact()
                .tooltip(locale.text(Text::OpenFolder))
                .on_press(cx.listener(move |this, (), _, cx| {
                    this.reveal_received_path(&target, cx);
                }));
        }
        if let Some(EntryTransferBadge::Paused { operation_id }) = transfer_badge {
            let resume_op = operation_id.clone();
            let resume_path = entry.canonical_path.clone();
            return Button::new(("rx-resume-entry", index), "")
                .icon(Icon::Play)
                .style(ButtonStyle::Ghost)
                .compact()
                .disabled(!session.can_download())
                .tooltip(locale.text(Text::Resume))
                .on_press(cx.listener(move |this, (), _, cx| {
                    this.resume_entry_transfer(&resume_op, &resume_path, cx);
                }));
        }
        if let Some(EntryTransferBadge::NeedsRedownload { operation_id }) = transfer_badge {
            let redl_op = operation_id.clone();
            let redl_path = entry.canonical_path.clone();
            return Button::new(("rx-redownload-entry", index), "")
                .icon(Icon::Refresh)
                .style(ButtonStyle::Ghost)
                .compact()
                .disabled(!session.can_download())
                .tooltip(locale.text(Text::Redownload))
                .on_press(cx.listener(move |this, (), _, cx| {
                    this.redownload_entry_transfer(&redl_op, &redl_path, cx);
                }));
        }
        let entry_downloading = matches!(transfer_badge, Some(EntryTransferBadge::Downloading));
        let is_dir = entry.kind == ReceiveEntryKind::Directory;
        let session_id = session.session_id.clone();
        let quick_path = entry.canonical_path.clone();
        let quick_name = entry.name.clone();
        let quick_kind = if is_dir {
            ReceiveTransferKind::Directory
        } else {
            ReceiveTransferKind::File
        };
        let quick_tip = if entry_downloading {
            Text::DownloadingBadge
        } else if is_dir {
            Text::DownloadThisFolder
        } else {
            Text::DownloadFile
        };
        let can_download = session.can_download() && !entry_downloading;

        Button::new(("rx-quick-dl", index), "")
            .icon(Icon::Download)
            .style(ButtonStyle::Ghost)
            .compact()
            .disabled(!can_download)
            .tooltip(locale.text(quick_tip))
            .on_press(cx.listener(move |this, (), _, cx| {
                this.start_entry_quick_download(
                    session_id.clone(),
                    quick_path.clone(),
                    quick_name.clone(),
                    quick_kind,
                    cx,
                );
            }))
    }
}
