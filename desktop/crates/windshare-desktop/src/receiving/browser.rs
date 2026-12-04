use super::{
    preview_model::can_preview_entry,
    state::{EntrySelectionState, EntryTransferBadge, content_path_text, file_icon_for_name},
};
use crate::{
    desktop::Desktop,
    localization::{Language, Text, language},
    model::Action,
    preferences::DownloadDirectorySettings,
};
use gpui::{Div, FontWeight, Role, div, prelude::*, px};
use windshare_host::{
    Model, ReceiveEntry, ReceiveEntryKind, ReceiveSession, ReceiveSessionState, ReceiveTransferKind,
};
use windshare_ui::{Button, ButtonStyle, Icon, Theme, Tone, column, icon, row};

struct ExplorerScope<'a> {
    model: &'a Model,
    session: &'a ReceiveSession,
    ancestry: &'a [String],
}

impl Desktop {
    pub(super) fn native_explorer_view(
        &self,
        theme: Theme,
        model: &Model,
        session: &ReceiveSession,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        let title = session.current_directory_name().map_or_else(
            || locale.text(Text::SharedFiles).to_owned(),
            Language::safe_display_name,
        );
        let retained = Self::matching_resumable_transfers(model, session);
        let ancestry = session.ancestry_ids();
        let scope = ExplorerScope {
            model,
            session,
            ancestry: &ancestry,
        };
        let show_inline_loading = session.loading_page
            && session.scan_discovered_entries.is_none()
            && !session.entries.is_empty();

        column()
            .gap(px(14.))
            .child(Self::native_session_topbar(
                theme,
                session,
                Some(title),
                true,
                cx,
            ))
            .when_some(
                Self::retained_resume_banner(theme, &retained, false, cx),
                gpui::ParentElement::child,
            )
            .when(session.breadcrumbs.len() > 1, |col| {
                col.child(Self::explorer_breadcrumbs(theme, session, cx))
            })
            .when_some(session.scan_discovered_entries, |col, count| {
                col.child(Self::explorer_loading_strip(
                    theme,
                    locale.scanning_entries(count),
                ))
            })
            .when(show_inline_loading, |col| {
                col.child(Self::explorer_loading_strip(
                    theme,
                    locale.loading_named_folder(&session.loading_directory_name),
                ))
            })
            .when_some(session.page_error.as_ref(), |col, error| {
                col.child(Self::explorer_page_error(theme, session, error, cx))
            })
            .when(!session.entries.is_empty(), |col| {
                col.child(self.explorer_list_header(theme, &scope, cx))
            })
            .child(self.explorer_entry_list(theme, &scope, cx))
            .when(session.page_index > 0 || session.has_more, |col| {
                col.child(Self::explorer_pagination(theme, session, cx))
            })
            .when(session.omitted_count > 0, |col| {
                col.child(theme.caption(locale.omitted_entries_note(session.omitted_count)))
            })
            .child(self.explorer_footer(theme, session, cx))
    }

    fn explorer_loading_strip(theme: Theme, label: String) -> Div {
        row()
            .gap(px(10.))
            .px(px(14.))
            .py(px(10.))
            .rounded(px(12.))
            .bg(theme.inset())
            .child(icon(Icon::Refresh, 15.).text_color(Tone::Lavender.text(theme)))
            .child(theme.caption(label))
    }

    pub(super) fn native_session_topbar(
        theme: Theme,
        session: &ReceiveSession,
        title: Option<String>,
        allow_refresh: bool,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        let (status_text, status_tone) = match session.state {
            ReceiveSessionState::Connected => (Text::SenderOnline, Tone::Mint),
            ReceiveSessionState::Reconnecting => (Text::Reconnecting, Tone::Peach),
            ReceiveSessionState::Stopped => (Text::ShareEnded, Tone::Neutral),
            _ => (Text::ConnectingSecurely, Tone::Lavender),
        };
        let session_id = session.session_id.clone();
        let page_index = session.page_index;
        let can_refresh = allow_refresh
            && matches!(session.state, ReceiveSessionState::Connected)
            && !session.loading_page;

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
                row()
                    .gap(px(6.))
                    .when(allow_refresh, |el| {
                        el.child(
                            Button::new("refresh-receive-page", "")
                                .icon(Icon::Refresh)
                                .style(ButtonStyle::Ghost)
                                .compact()
                                .disabled(!can_refresh)
                                .tooltip(locale.text(Text::Refresh))
                                .on_press(cx.listener(move |this, (), window, cx| {
                                    this.browse_native_page(
                                        session_id.clone(),
                                        page_index,
                                        true,
                                        window,
                                        cx,
                                    );
                                })),
                        )
                    })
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
                    ),
            )
    }

    fn explorer_list_header(
        &self,
        theme: Theme,
        scope: &ExplorerScope<'_>,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        let session = scope.session;
        let page_state = self
            .receive_ui
            .page_selection_state(&session.entries, scope.ancestry);
        let summary = self.receive_ui.selection_summary();
        let entries = session.entries.clone();
        let parent_ancestry = scope.ancestry.to_vec();

        row()
            .justify_between()
            .flex_wrap()
            .gap(px(10.))
            .px(px(8.))
            .py(px(2.))
            .child(
                div()
                    .id("rx-select-page")
                    .role(Role::CheckBox)
                    .aria_selected(page_state == EntrySelectionState::Selected)
                    .flex()
                    .items_center()
                    .gap(px(10.))
                    .cursor_pointer()
                    .on_click(cx.listener(move |this, _, _, cx| {
                        cx.stop_propagation();
                        this.receive_ui.toggle_page(&entries, &parent_ancestry);
                        cx.notify();
                    }))
                    .child(Self::checkbox_box(theme, page_state))
                    .child(theme.caption(locale.text(Text::SelectPage))),
            )
            .when(!summary.is_empty(), |el| {
                el.child(theme.caption(locale.selection_summary(
                    summary.folders,
                    summary.files,
                    summary.excluded,
                )))
            })
    }

    fn checkbox_box(theme: Theme, state: EntrySelectionState) -> Div {
        let active = state != EntrySelectionState::Unselected;
        let accent = Tone::Lavender.accent(theme);
        div()
            .flex()
            .items_center()
            .justify_center()
            .size(px(20.))
            .rounded(px(6.))
            .border_1()
            .border_color(if active { accent } else { theme.border() })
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
                        let label = if crumb.name.is_empty() {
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
                                    .on_press(cx.listener(move |this, (), window, cx| {
                                        this.browse_native_breadcrumb(
                                            session_id.clone(),
                                            index,
                                            window,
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
                        this.retry_native_browse(session_id.clone(), cx);
                    })),
            )
    }

    fn explorer_entry_list(
        &self,
        theme: Theme,
        scope: &ExplorerScope<'_>,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        let session = scope.session;
        if session.entries.is_empty() {
            let label = if session.loading_page {
                locale.loading_named_folder(&session.loading_directory_name)
            } else {
                locale.text(Text::EmptyFolder).to_owned()
            };
            return column()
                .items_center()
                .justify_center()
                .py(px(40.))
                .border_t_1()
                .border_color(theme.border())
                .child(theme.caption(label));
        }

        let has_previewable_entry =
            session.can_download() && session.entries.iter().any(can_preview_entry);
        column()
            .when(session.loading_page, |el| el.opacity(0.6))
            .children(session.entries.iter().enumerate().map(|(index, entry)| {
                self.explorer_entry_row(theme, scope, index, entry, has_previewable_entry, cx)
            }))
    }

    fn explorer_entry_row(
        &self,
        theme: Theme,
        scope: &ExplorerScope<'_>,
        index: usize,
        entry: &ReceiveEntry,
        reserve_preview_column: bool,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        let session = scope.session;
        let model = scope.model;
        let ancestry = scope.ancestry;
        let is_dir = entry.kind == ReceiveEntryKind::Directory;
        let selection_state = self.receive_ui.entry_selection_state(entry, ancestry);
        let (symbol, tone) = if is_dir {
            (Icon::Folder, Tone::Peach)
        } else {
            file_icon_for_name(&entry.name)
        };
        let display_name = Language::safe_display_name(&entry.name);
        let size_label = entry.size.map(Language::format_bytes);
        let transfer_badge = self
            .receive_ui
            .entry_transfer_badge(model, &entry.canonical_path);
        let entry_downloading = transfer_badge == Some(EntryTransferBadge::Downloading);
        let row_badge = transfer_badge.map(|badge| match badge {
            EntryTransferBadge::Downloading => (Text::DownloadingBadge, Tone::Lavender),
            EntryTransferBadge::Downloaded => (Text::DownloadedBadge, Tone::Mint),
        });

        let toggle_entry = entry.clone();
        let toggle_ancestry = ancestry.to_vec();
        let checkbox = div()
            .id(("rx-check", index))
            .role(Role::CheckBox)
            .aria_selected(selection_state == EntrySelectionState::Selected)
            .cursor_pointer()
            .on_click(cx.listener(move |this, _, _, cx| {
                cx.stop_propagation();
                this.receive_ui
                    .toggle_entry(&toggle_entry, &toggle_ancestry);
                cx.notify();
            }))
            .child(Self::checkbox_box(theme, selection_state));

        let session_id_open = session.session_id.clone();
        let dir_id = entry.node_id.clone();
        let dir_name = entry.name.clone();
        let previewable = can_preview_entry(entry) && session.can_download();
        let selecting = !self.receive_ui.selection_summary().is_empty();
        let preview_session_row = session.session_id.clone();
        let preview_entry_row = entry.clone();
        let file_toggle_entry = entry.clone();
        let file_toggle_ancestry = ancestry.to_vec();
        let middle = row()
            .id(("rx-entry", index))
            .flex_1()
            .min_w_0()
            .gap(px(12.))
            .py(px(4.))
            .when(is_dir && !session.loading_page, |el| {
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
            .when(!is_dir && (!previewable || selecting), |el| {
                el.cursor_pointer()
                    .on_click(cx.listener(move |this, _, _, cx| {
                        this.receive_ui
                            .toggle_entry(&file_toggle_entry, &file_toggle_ancestry);
                        cx.notify();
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
            .when_some(row_badge, |el, (label, badge_tone)| {
                el.child(theme.badge(locale.text(label), badge_tone))
            })
            .when_some(size_label, |el, size| el.child(theme.caption(size)))
            .when(is_dir, |el| {
                el.child(icon(Icon::Chevron, 16.).text_color(theme.muted_text()))
            });

        let preview_session_btn = session.session_id.clone();
        let preview_entry_btn = entry.clone();
        row()
            .gap(px(10.))
            .px(px(8.))
            .py(px(8.))
            .rounded(px(10.))
            .border_t_1()
            .border_color(theme.border())
            .hover(|style| style.bg(theme.inset()))
            .child(checkbox)
            .child(middle)
            .when(previewable, |el| {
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
            .when(!previewable && reserve_preview_column, |el| {
                // Keep the file size column aligned across previewable and non-previewable rows.
                el.child(div().w(px(34.)).flex_shrink_0())
            })
            .child(Self::explorer_entry_quick_download(
                session,
                index,
                entry,
                entry_downloading,
                cx,
            ))
    }

    fn explorer_entry_quick_download(
        session: &ReceiveSession,
        index: usize,
        entry: &ReceiveEntry,
        entry_downloading: bool,
        cx: &Context<Self>,
    ) -> Button {
        let locale = language(cx);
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
                    .on_press(cx.listener(move |this, (), window, cx| {
                        this.browse_native_page(prev_session.clone(), prev_page, false, window, cx);
                    })),
            )
            .child(theme.caption(locale.page_label(session.page_index)))
            .child(
                Button::new("rx-next-page", locale.text(Text::NextPage))
                    .icon(Icon::Arrow)
                    .style(ButtonStyle::Ghost)
                    .compact()
                    .disabled(!session.has_more || session.loading_page)
                    .on_press(cx.listener(move |this, (), window, cx| {
                        this.browse_native_page(next_session.clone(), next_page, false, window, cx);
                    })),
            )
    }

    fn explorer_footer(&self, theme: Theme, session: &ReceiveSession, cx: &Context<Self>) -> Div {
        let locale = language(cx);
        let summary = self.receive_ui.selection_summary();
        let session_id = session.session_id.clone();
        let can_download = session.can_download();
        let in_subdir = session.is_in_subdirectory();
        let scope_path = in_subdir
            .then(|| session.current_canonical_path())
            .flatten();
        let scope_name = session.current_directory_name().map(str::to_owned);

        let primary_label = if !summary.is_empty() {
            locale.receive_selection_action(summary.folders, summary.files, summary.excluded)
        } else if in_subdir {
            locale.text(Text::ReceiveCurrentFolder).to_owned()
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
                    .when(!summary.is_empty(), |el| {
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
                                this.download_explorer_selection(
                                    session_id.clone(),
                                    scope_path.clone(),
                                    scope_name.clone(),
                                    cx,
                                );
                            })),
                    ),
            )
    }

    pub(super) fn save_folder_pill(id: &'static str, cx: &Context<Self>) -> Button {
        let locale = language(cx);
        let settings = cx.global::<DownloadDirectorySettings>();
        let folder = settings.display_name();
        let tooltip = locale.save_folder_tooltip(&settings.display_path());
        Self::button(
            id,
            locale.save_to_folder(&folder),
            Icon::Folder,
            ButtonStyle::Secondary,
            Action::ChooseSaveDirectory,
            cx,
        )
        .compact()
        .tooltip(tooltip)
    }
}
