use super::{
    browser::ExplorerScope,
    browser_table as table,
    preview_model::can_preview_entry,
    state::{
        EntrySelectionState, EntryTransferBadge, LONG_NAME_TOOLTIP_COLUMNS, SelectionAction,
        display_width_columns, file_icon_for_name,
    },
};
use crate::{
    desktop::Desktop,
    feedback::ToastAnchor,
    localization::{Language, Text, format_bytes, language},
};
use gpui::{Div, FontWeight, Role, SharedString, Stateful, Window, div, prelude::*, px};
use std::sync::Arc;
use windshare_host::{
    BrowseLoading, Model, ReceiveEntry, ReceiveEntryKind, ReceivePageError, ReceiveSession,
    ReceiveTransferKind,
};
use windshare_ui::{
    Button, ButtonStyle, Icon, StatefulHover, Theme, Tone, column, icon, row, tabular_figures,
    text_tooltip,
};

#[cfg(test)]
#[path = "browser_rows_tests.rs"]
mod tests;

const EMPTY_STATE_ICON_SIZE: f32 = 48.;
const EMPTY_STATE_DETAIL_MAX_WIDTH: f32 = 420.;

/// Exhaustive presentation states when a directory page has zero visible entries,
/// keeping directories whose entries were all omitted by the sender distinct from
/// genuinely empty folders.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum EmptyEntryListState<'a> {
    Loading(&'a BrowseLoading),
    Error(&'a ReceivePageError),
    AllOmitted(u64),
    Empty,
}

impl<'a> EmptyEntryListState<'a> {
    const fn from_session(session: &'a ReceiveSession) -> Option<Self> {
        if !session.entries.is_empty() {
            return None;
        }
        if let Some(loading) = session.browse_loading.as_ref() {
            return Some(Self::Loading(loading));
        }
        if let Some(error) = session.page_error.as_ref() {
            return Some(Self::Error(error));
        }
        if session.omitted_count > 0 {
            return Some(Self::AllOmitted(session.omitted_count));
        }
        Some(Self::Empty)
    }
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum OpenEntryAction {
    Directory,
    Preview,
}

impl OpenEntryAction {
    fn for_entry(entry: &ReceiveEntry, session: &ReceiveSession) -> Option<Self> {
        match entry.kind {
            ReceiveEntryKind::Directory if session.can_browse() && !session.is_loading_page() => {
                Some(Self::Directory)
            }
            ReceiveEntryKind::File if session.can_download() && can_preview_entry(entry) => {
                Some(Self::Preview)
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
        // The viewport ends at the actual footer, even when controls wrap or the dock grows.
        let viewport = column().relative().flex_1().min_h_0();
        let viewport = if let Some(state) = EmptyEntryListState::from_session(scope.session) {
            viewport.child(Self::explorer_empty_state(theme, scope.session, state, cx))
        } else {
            viewport.child(Self::explorer_scroller(theme, scope, window, cx))
        };
        viewport.when_some(
            self.toast_at(ToastAnchor::ExplorerList, theme, cx),
            |list, toast| list.child(table::list_toast(toast)),
        )
    }

    fn explorer_scroller(
        theme: Theme,
        scope: &ExplorerScope<'_>,
        window: &Window,
        cx: &Context<Self>,
    ) -> Stateful<Div> {
        let locale = language(cx);
        let session = scope.session;
        let scroll_id = gpui::SharedString::from(format!(
            "rx-list:{}:{}:{}",
            session.session_id, session.current_directory, session.page_index
        ));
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
                Self::explorer_entry_row(theme, scope, index, entry, window, cx)
            }))
            .when(session.omitted_count > 0, |col| {
                col.child(
                    div()
                        .px(px(10.))
                        .pt(px(10.))
                        .pb(px(4.))
                        .child(theme.caption(locale.omitted_entries_note(session.omitted_count))),
                )
            })
    }

    fn explorer_empty_state(
        theme: Theme,
        session: &ReceiveSession,
        state: EmptyEntryListState<'_>,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        let container = column()
            .flex_1()
            .min_h_0()
            .items_center()
            .justify_center()
            .gap(px(12.))
            .px(px(24.))
            .py(px(40.));
        match state {
            EmptyEntryListState::Loading(loading) => container
                .child(theme.icon_tile(Icon::Folder, Tone::Neutral, EMPTY_STATE_ICON_SIZE))
                .child(
                    theme
                        .caption(locale.browse_loading_label(loading))
                        .text_center(),
                )
                .child(
                    div()
                        .w(px(180.))
                        .child(theme.indeterminate_progress(Tone::Lavender, cx.reduce_motion())),
                ),
            EmptyEntryListState::Error(error) => {
                let in_subdir = session.is_in_subdirectory();
                let detail = locale.browse_page_error_detail(error, !in_subdir);
                container
                    .child(theme.icon_tile(Icon::Alert, Tone::Rose, EMPTY_STATE_ICON_SIZE))
                    .child(
                        theme
                            .heading(locale.text(Text::DirectoryLoadFailed), 16.)
                            .text_center(),
                    )
                    .when(!detail.is_empty(), |col| {
                        col.child(
                            theme
                                .caption(detail)
                                .text_center()
                                .max_w(px(EMPTY_STATE_DETAIL_MAX_WIDTH)),
                        )
                    })
                    .child(Self::explorer_empty_error_action(session, error, cx))
            }
            EmptyEntryListState::AllOmitted(omitted_count) => container
                .child(theme.icon_tile(Icon::Alert, Tone::Peach, EMPTY_STATE_ICON_SIZE))
                .child(
                    theme
                        .heading(locale.text(Text::NoAvailableFolderItems), 16.)
                        .text_center(),
                )
                .child(
                    theme
                        .caption(locale.omitted_entries_note(omitted_count))
                        .text_center()
                        .max_w(px(EMPTY_STATE_DETAIL_MAX_WIDTH)),
                ),
            EmptyEntryListState::Empty => container
                .child(theme.icon_tile(Icon::Folder, Tone::Neutral, EMPTY_STATE_ICON_SIZE))
                .child(theme.caption(locale.text(Text::EmptyFolder)).text_center()),
        }
    }

    fn explorer_empty_error_action(
        session: &ReceiveSession,
        error: &ReceivePageError,
        cx: &Context<Self>,
    ) -> Button {
        let locale = language(cx);
        let session_id = session.session_id.clone();
        if error.retryable {
            Button::new("retry-empty-browse-page", locale.text(Text::Retry))
                .icon(Icon::Refresh)
                .style(ButtonStyle::Secondary)
                .compact()
                .disabled(!session.can_browse())
                .on_press(cx.listener(move |this, (), _, cx| {
                    this.retry_native_browse(session_id.clone(), cx);
                }))
        } else if session.is_in_subdirectory() {
            let parent_idx = session.breadcrumbs.len().saturating_sub(2);
            Button::new("parent-empty-browse-page", locale.text(Text::ParentFolder))
                .icon(Icon::ArrowLeft)
                .style(ButtonStyle::Secondary)
                .compact()
                .disabled(!session.can_browse())
                .on_press(cx.listener(move |this, (), window, cx| {
                    this.browse_native_breadcrumb(session_id.clone(), parent_idx, window, cx);
                }))
        } else {
            Button::new(
                "open-another-link-browse-page",
                locale.text(Text::AnotherLink),
            )
            .icon(Icon::Link)
            .style(ButtonStyle::Secondary)
            .compact()
            .on_press(cx.listener(|this, (), window, cx| {
                this.reset_native_receive(window, cx);
            }))
        }
    }

    fn explorer_entry_row(
        theme: Theme,
        scope: &ExplorerScope<'_>,
        index: usize,
        entry: &ReceiveEntry,
        window: &Window,
        cx: &Context<Self>,
    ) -> Stateful<Div> {
        let session = scope.session;
        let state = scope.page_selection.entry_state(index);
        let display_name = SharedString::from(Language::safe_display_name(&entry.name));
        let check = table::selection_control(
            theme,
            ("rx-check", index),
            display_name.clone(),
            state,
            window,
            session.can_download().then(|| {
                let snapshot = Arc::clone(scope.model);
                cx.listener(move |this, _, _, cx| {
                    this.toggle_native_receive_entry(&snapshot, index, cx);
                })
            }),
        );
        let badge = scope
            .host_badges
            .get(entry.canonical_path.as_str())
            .copied();
        let name = Self::explorer_entry_name(theme, scope, index, entry, display_name, window, cx);
        let name_cell = row()
            .h_full()
            .gap(px(table::NAME_GAP))
            .child(name)
            .when_some(badge, |el, badge| {
                let (label, tone) = match badge {
                    EntryTransferBadge::Downloading => (Text::DownloadingBadge, Tone::Lavender),
                    EntryTransferBadge::Paused { .. } => (Text::Paused, Tone::Neutral),
                    EntryTransferBadge::ReviewFiles { .. } => (Text::ReviewFiles, Tone::Peach),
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
                    .caption(format_bytes(bytes))
                    .font_features(tabular_figures()),
            )
        });
        table::columns(
            check,
            name_cell,
            size,
            Self::explorer_entry_trailing_action(scope, index, entry, badge, cx)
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
        scope: &ExplorerScope<'_>,
        index: usize,
        entry: &ReceiveEntry,
        display_name: SharedString,
        window: &Window,
        cx: &Context<Self>,
    ) -> Stateful<Div> {
        let is_dir = entry.kind == ReceiveEntryKind::Directory;
        let action = OpenEntryAction::for_entry(entry, scope.session);
        let (symbol, tone) = if is_dir {
            (Icon::Folder, Tone::Peach)
        } else {
            file_icon_for_name(&entry.name)
        };
        let long = display_width_columns(&display_name) > LONG_NAME_TOOLTIP_COLUMNS;
        let previewable = action == Some(OpenEntryAction::Preview);
        let label: SharedString = if previewable {
            format!("{} · {display_name}", language(cx).text(Text::Preview)).into()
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
                let snapshot = Arc::clone(scope.model);
                el.role(Role::Link)
                    .aria_label(label)
                    .focusable()
                    .tab_index(0)
                    .cursor_pointer()
                    .hover_tracked(window, |style| {
                        style.underline().text_color(theme.accent_text())
                    })
                    .focus_visible(|style| style.underline().bg(theme.inset()))
                    .on_click(cx.listener(move |this, _, window, cx| {
                        this.open_native_receive_entry(&snapshot, index, action, window, cx);
                    }))
            })
    }

    fn explorer_entry_trailing_action(
        scope: &ExplorerScope<'_>,
        index: usize,
        entry: &ReceiveEntry,
        transfer_badge: Option<EntryTransferBadge<'_>>,
        cx: &Context<Self>,
    ) -> Button {
        let session = scope.session;
        let locale = language(cx);
        if let Some(EntryTransferBadge::Downloaded { reveal_target, .. }) = transfer_badge {
            let target = reveal_target.to_owned();
            return Button::new(("rx-reveal-entry", index), "")
                .icon(Icon::Folder)
                .tooltip(locale.text(Text::OpenFolder))
                .on_press(cx.listener(move |this, (), _, cx| {
                    this.reveal_received_path(&target, cx);
                }));
        }
        if let Some(EntryTransferBadge::Paused { operation_id }) = transfer_badge {
            let resume_op = operation_id.to_owned();
            return Button::new(("rx-resume-entry", index), "")
                .icon(Icon::Play)
                .disabled(!session.can_download())
                .tooltip(locale.text(Text::Resume))
                .on_press(cx.listener(move |this, (), _, cx| {
                    this.resume_entry_transfer(&resume_op, cx);
                }));
        }
        if let Some(EntryTransferBadge::ReviewFiles { operation_id }) = transfer_badge {
            let id = operation_id.to_owned();
            return Button::new(("rx-review-entry", index), "")
                .icon(Icon::Alert)
                .tooltip(locale.text(Text::ReviewFiles))
                .on_press(cx.listener(move |this, (), window, cx| {
                    this.review_transfer_files(&id, window, cx);
                }));
        }
        if let Some(EntryTransferBadge::NeedsRedownload { operation_id }) = transfer_badge {
            let redl_op = operation_id.to_owned();
            return Button::new(("rx-redownload-entry", index), "")
                .icon(Icon::Refresh)
                .disabled(!session.can_download())
                .tooltip(locale.text(Text::Redownload))
                .on_press(cx.listener(move |this, (), window, cx| {
                    this.redownload_entry_transfer(&redl_op, window, cx);
                }));
        }
        if let Some(EntryTransferBadge::NeedsNewLink { reveal_target }) = transfer_badge {
            if let Some(target) = reveal_target {
                let target = target.to_owned();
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
        let quick_tip = if entry_downloading {
            Text::DownloadingBadge
        } else if is_dir {
            Text::DownloadThisFolder
        } else {
            Text::DownloadFile
        };
        let can_download = session.can_download() && !entry_downloading;
        let snapshot = Arc::clone(scope.model);

        Button::new(("rx-quick-dl", index), "")
            .icon(Icon::Download)
            .disabled(!can_download)
            .tooltip(locale.text(quick_tip))
            .on_press(cx.listener(move |this, (), window, cx| {
                this.start_native_receive_entry_quick_download(&snapshot, index, window, cx);
            }))
    }

    fn toggle_native_receive_entry(
        &mut self,
        snapshot: &Model,
        index: usize,
        cx: &mut Context<Self>,
    ) {
        let Some((rendered, entry, caps)) =
            self.resolve_live_rendered_entry(snapshot, index, "toggle_entry", cx)
        else {
            return;
        };
        if !caps.can_download {
            return;
        }
        self.change_receive_selection(rendered, SelectionAction::ToggleEntry(entry), cx);
    }

    fn open_native_receive_entry(
        &mut self,
        snapshot: &Model,
        index: usize,
        action: OpenEntryAction,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        let Some((rendered, entry, caps)) =
            self.resolve_live_rendered_entry(snapshot, index, "open_entry", cx)
        else {
            return;
        };
        match action {
            OpenEntryAction::Directory => {
                if caps.can_browse
                    && !caps.is_loading_page
                    && entry.kind == ReceiveEntryKind::Directory
                {
                    self.browse_native_directory(
                        rendered.session_id.clone(),
                        entry.node_id.clone(),
                        entry.name.clone(),
                        window,
                        cx,
                    );
                }
            }
            OpenEntryAction::Preview => {
                if caps.can_download
                    && entry.kind == ReceiveEntryKind::File
                    && can_preview_entry(entry)
                {
                    self.open_receive_preview_lightbox(
                        rendered.session_id.clone(),
                        entry,
                        window,
                        cx,
                    );
                }
            }
        }
    }

    fn start_native_receive_entry_quick_download(
        &mut self,
        snapshot: &Model,
        index: usize,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        let Some((rendered, entry, caps)) =
            self.resolve_live_rendered_entry(snapshot, index, "quick_download", cx)
        else {
            return;
        };
        if !caps.can_download {
            return;
        }
        let kind = match entry.kind {
            ReceiveEntryKind::Directory => ReceiveTransferKind::Directory,
            ReceiveEntryKind::File => ReceiveTransferKind::File,
        };
        self.start_entry_quick_download(
            rendered.session_id.clone(),
            entry.canonical_path.clone(),
            entry.name.clone(),
            kind,
            window,
            cx,
        );
    }
}
