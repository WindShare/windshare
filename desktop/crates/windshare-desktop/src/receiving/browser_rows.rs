use super::{
    browser::ExplorerScope,
    browser_table as table,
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
    Button, ButtonStyle, Icon, StatefulHover, Theme, Tone, column, icon, row, tabular_figures,
    text_tooltip,
};

enum OpenEntry {
    Directory { id: String, name: String },
    Preview(ReceiveEntry),
}

impl OpenEntry {
    fn for_entry(entry: &ReceiveEntry, session: &ReceiveSession) -> Option<Self> {
        match entry.kind {
            ReceiveEntryKind::Directory if session.can_browse() && !session.is_loading_page() => {
                Some(Self::Directory {
                    id: entry.node_id.clone(),
                    name: entry.name.clone(),
                })
            }
            ReceiveEntryKind::File if session.can_download() && can_preview_entry(entry) => {
                Some(Self::Preview(entry.clone()))
            }
            _ => None,
        }
    }
}

impl Desktop {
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
                let in_subdir = session.is_in_subdirectory();
                let detail = locale.browse_page_error_detail(error, !in_subdir);
                let action = if error.retryable {
                    Button::new("retry-empty-browse-page", locale.text(Text::Retry))
                        .icon(Icon::Refresh)
                        .style(ButtonStyle::Secondary)
                        .compact()
                        .disabled(!session.can_browse())
                        .on_press(cx.listener(move |this, (), _, cx| {
                            this.retry_native_browse(session_id.clone(), cx);
                        }))
                } else if in_subdir {
                    let parent_idx = session.breadcrumbs.len().saturating_sub(2);
                    Button::new("parent-empty-browse-page", locale.text(Text::ParentFolder))
                        .icon(Icon::ArrowLeft)
                        .style(ButtonStyle::Secondary)
                        .compact()
                        .disabled(!session.can_browse())
                        .on_press(cx.listener(move |this, (), window, cx| {
                            this.browse_native_breadcrumb(
                                session_id.clone(),
                                parent_idx,
                                window,
                                cx,
                            );
                        }))
                } else {
                    Button::new(
                        "open-another-link-browse-page",
                        locale.text(Text::OpenAnotherLink),
                    )
                    .icon(Icon::Link)
                    .style(ButtonStyle::Secondary)
                    .compact()
                    .on_press(cx.listener(|this, (), window, cx| {
                        this.reset_native_receive(window, cx);
                    }))
                };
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
                    .child(action);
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
                .px(px(table::LIST_INSET))
                .py(px(8.))
                .gap(px(table::ROW_GAP))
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
        let session = scope.session;
        let state = self.receive_ui.entry_selection_state(entry, scope.ancestry);
        let display_name = Language::safe_display_name(&entry.name);
        let check = table::selection_control(
            theme,
            ("rx-check", index),
            display_name.clone(),
            state,
            window,
            session.can_download().then(|| {
                let entry = entry.clone();
                let ancestry = scope.ancestry.to_vec();
                cx.listener(move |this, _, _, cx| {
                    this.receive_ui.toggle_entry(&entry, &ancestry);
                    cx.notify();
                })
            }),
        );
        let badge = self.receive_ui.resolve_entry_transfer_badge(
            scope.model_revision,
            &scope.host_badges,
            &entry.canonical_path,
        );
        let name =
            Self::explorer_entry_name(theme, session, index, entry, display_name, window, cx);
        let name_cell = row()
            .h_full()
            .gap(px(table::NAME_GAP))
            .child(name)
            .when_some(badge, |el, badge| {
                let (label, tone) = match badge {
                    EntryTransferBadge::Downloading => (Text::DownloadingBadge, Tone::Lavender),
                    EntryTransferBadge::Paused { .. } => (Text::Paused, Tone::Neutral),
                    EntryTransferBadge::NeedsRedownload { .. } => {
                        (Text::RedownloadBadge, Tone::Peach)
                    }
                    EntryTransferBadge::NeedsNewLink { .. } => (Text::NewLinkNeeded, Tone::Peach),
                    EntryTransferBadge::Downloaded { .. } => (Text::DownloadedBadge, Tone::Mint),
                };
                el.child(div().flex_1())
                    .child(theme.badge(language(cx).text(label), tone))
            });
        let selected = state != EntrySelectionState::Unselected;
        let selected_surface = table::SELECTION_TONE.surface(theme);
        let size = div().when_some(entry.size, |el, bytes| {
            el.child(
                theme
                    .caption(Language::format_bytes(bytes))
                    .font_features(tabular_figures()),
            )
        });
        table::columns(
            check,
            name_cell,
            size,
            Self::explorer_entry_trailing_action(session, index, entry, badge, cx)
                .style(ButtonStyle::Ghost)
                .compact(),
        )
        .id(("rx-row", index))
        .h(px(table::ROW_HEIGHT))
        .rounded(px(10.))
        .when(selected, |el| el.bg(selected_surface))
        .hover_tracked(window, |el| {
            el.bg(if selected {
                selected_surface
            } else {
                theme.inset()
            })
        })
    }

    fn explorer_entry_name(
        theme: Theme,
        session: &ReceiveSession,
        index: usize,
        entry: &ReceiveEntry,
        display_name: String,
        window: &Window,
        cx: &Context<Self>,
    ) -> Stateful<Div> {
        let is_dir = entry.kind == ReceiveEntryKind::Directory;
        let action = OpenEntry::for_entry(entry, session);
        let (symbol, tone) = if is_dir {
            (Icon::Folder, Tone::Peach)
        } else {
            file_icon_for_name(&entry.name)
        };
        let long = display_width_columns(&display_name) > LONG_NAME_TOOLTIP_COLUMNS;
        let previewable = matches!(action, Some(OpenEntry::Preview(_)));
        let label = if previewable {
            format!("{} · {display_name}", language(cx).text(Text::Preview))
        } else {
            display_name.clone()
        };
        let tooltip = (long || previewable).then(|| label.clone());
        // The flexible name column owns the remaining whitespace. Only its content-sized
        // child opens an entry, so moving across the size or gaps never activates a file.
        row()
            .id(("rx-name", index))
            .min_w_0()
            .h_full()
            .rounded(px(6.))
            .gap(px(table::NAME_GAP))
            .text_size(px(table::FILENAME_SIZE))
            .font_weight(if is_dir {
                FontWeight::MEDIUM
            } else {
                FontWeight::NORMAL
            })
            .text_color(theme.text())
            .child(theme.icon_tile(symbol, tone, table::ICON_TILE_SIZE))
            .child(div().min_w_0().truncate().child(display_name))
            .when(is_dir, |el| {
                el.child(icon(Icon::Chevron, 14.).text_color(theme.muted_text()))
            })
            .when_some(tooltip, |el, hint| el.tooltip(text_tooltip(hint)))
            .when_some(action, |el, action| {
                let session_id = session.session_id.clone();
                el.role(Role::Link)
                    .aria_label(label)
                    .focusable()
                    .tab_index(0)
                    .cursor_pointer()
                    .hover_tracked(window, |style| {
                        style.underline().text_color(theme.accent_text())
                    })
                    .focus_visible(|style| style.underline().bg(theme.inset()))
                    .on_click(cx.listener(move |this, _, window, cx| match &action {
                        OpenEntry::Directory { id, name } => this.browse_native_directory(
                            session_id.clone(),
                            id.clone(),
                            name.clone(),
                            window,
                            cx,
                        ),
                        OpenEntry::Preview(file) => {
                            this.open_receive_preview_lightbox(
                                session_id.clone(),
                                file,
                                window,
                                cx,
                            );
                        }
                    }))
            })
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
                .disabled(!session.can_download())
                .tooltip(locale.text(Text::Redownload))
                .on_press(cx.listener(move |this, (), _, cx| {
                    this.redownload_entry_transfer(&redl_op, &redl_path, cx);
                }));
        }
        if let Some(EntryTransferBadge::NeedsNewLink { reveal_target }) = transfer_badge {
            if let Some(target) = reveal_target {
                let target = target.clone();
                return Button::new(("rx-reveal-entry", index), "")
                    .icon(Icon::Folder)
                    .tooltip(locale.text(Text::OpenFolder))
                    .on_press(cx.listener(move |this, (), _, cx| {
                        this.reveal_received_path(&target, cx);
                    }));
            }
            return Button::new(("rx-new-link-entry", index), "")
                .icon(Icon::Alert)
                .disabled(true)
                .tooltip(locale.text(Text::SourceChangedNeedsNewLink));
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
