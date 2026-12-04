use super::state::{content_path_text, file_icon_for_name};
use crate::{
    desktop::Desktop,
    localization::{Language, Text, language},
    model::Action,
    preferences::DownloadDirectorySettings,
};
use gpui::{Div, FontWeight, Role, div, prelude::*, px};
use windshare_host::{
    Model, ReceiveEntry, ReceiveEntryKind, ReceiveSession, ReceiveSessionState,
    ReceiveTransferKind, ReceiveTransferState,
};
use windshare_ui::{Button, ButtonStyle, Icon, Theme, Tone, column, icon, row};

impl Desktop {
    pub(super) fn native_explorer_view(
        &self,
        theme: Theme,
        model: &Model,
        session: &ReceiveSession,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        let root_title = if session.breadcrumbs.len() <= 1 && session.entries.len() == 1 {
            Language::safe_display_name(&session.entries[0].name)
        } else {
            locale.text(Text::SharedFiles).to_owned()
        };
        let retained = Self::matching_retained_transfers(model, session);

        column()
            .gap(px(14.))
            .child(Self::native_session_topbar(
                theme,
                session,
                Some(root_title),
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
            .when(!session.entries.is_empty(), |col| {
                col.child(self.explorer_list_header(theme, session, cx))
            })
            .child(self.explorer_entry_list(theme, model, session, cx))
            .when(session.page_index > 0 || session.has_more, |col| {
                col.child(Self::explorer_pagination(theme, session, cx))
            })
            .when(session.omitted_count > 0, |col| {
                col.child(theme.caption(locale.omitted_entries_note(session.omitted_count)))
            })
            .child(self.explorer_footer(theme, session, cx))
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
                                .on_press(cx.listener(move |this, (), _, cx| {
                                    this.browse_native_page(
                                        session_id.clone(),
                                        page_index,
                                        true,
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
        session: &ReceiveSession,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        let all_selected = self.receive_ui.all_page_selected(&session.entries);
        let entries = session.entries.clone();
        row().gap(px(10.)).px(px(8.)).py(px(2.)).child(
            div()
                .id("rx-select-page")
                .role(Role::CheckBox)
                .aria_selected(all_selected)
                .flex()
                .items_center()
                .gap(px(10.))
                .cursor_pointer()
                .on_click(cx.listener(move |this, _, _, cx| {
                    cx.stop_propagation();
                    this.receive_ui.toggle_page(&entries);
                    cx.notify();
                }))
                .child(Self::checkbox_box(theme, all_selected, false))
                .child(theme.caption(locale.text(Text::SelectPage))),
        )
    }

    fn checkbox_box(theme: Theme, selected: bool, inherited: bool) -> Div {
        let accent = if inherited {
            Tone::Lavender.accent(theme).opacity(0.55)
        } else {
            Tone::Lavender.accent(theme)
        };
        div()
            .flex()
            .items_center()
            .justify_center()
            .size(px(20.))
            .rounded(px(6.))
            .border_1()
            .border_color(if selected { accent } else { theme.border() })
            .bg(if selected { accent } else { theme.surface() })
            .when(selected, |el| {
                el.child(icon(Icon::Check, 13.).text_color(theme.surface()))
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
        model: &Model,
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
            session.entries.iter().enumerate().map(|(index, entry)| {
                self.explorer_entry_row(theme, model, session, index, entry, cx)
            }),
        )
    }

    fn entry_status_badge(&self, model: &Model, canonical_path: &str) -> Option<(Text, Tone)> {
        let op_id = self.receive_ui.entry_transfer_op(canonical_path)?;
        let transfer = model
            .receives
            .iter()
            .find(|item| item.operation_id == op_id)?;
        if transfer.is_active() {
            Some((Text::DownloadingBadge, Tone::Lavender))
        } else if transfer.state == ReceiveTransferState::Completed {
            Some((Text::DownloadedBadge, Tone::Mint))
        } else {
            None
        }
    }

    fn explorer_entry_row(
        &self,
        theme: Theme,
        model: &Model,
        session: &ReceiveSession,
        index: usize,
        entry: &ReceiveEntry,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        let is_dir = entry.kind == ReceiveEntryKind::Directory;
        let inherited = self
            .receive_ui
            .is_covered_by_ancestor(&entry.canonical_path);
        let selected = self.receive_ui.is_selected(&entry.canonical_path);
        let (symbol, tone) = if is_dir {
            (Icon::Folder, Tone::Peach)
        } else {
            file_icon_for_name(&entry.name)
        };
        let display_name = Language::safe_display_name(&entry.name);
        let size_label = entry.size.map(Language::format_bytes);
        let row_badge = self.entry_status_badge(model, &entry.canonical_path);

        let toggle_path = entry.canonical_path.clone();
        let entry_kind = entry.kind;
        let checkbox = div()
            .id(("rx-check", index))
            .role(Role::CheckBox)
            .aria_selected(selected)
            .when(!inherited, |el| {
                el.cursor_pointer()
                    .on_click(cx.listener(move |this, _, _, cx| {
                        cx.stop_propagation();
                        this.receive_ui.toggle_entry(&toggle_path, entry_kind);
                        cx.notify();
                    }))
            })
            .child(Self::checkbox_box(theme, selected, inherited));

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
            .when_some(row_badge, |el, (label, badge_tone)| {
                el.child(theme.badge(locale.text(label), badge_tone))
            })
            .when_some(size_label, |el, size| el.child(theme.caption(size)))
            .when(is_dir, |el| {
                el.child(icon(Icon::Chevron, 16.).text_color(theme.muted_text()))
            });

        let session_id_dl = session.session_id.clone();
        let quick_path = entry.canonical_path.clone();
        let quick_name = entry.name.clone();
        let quick_kind = if is_dir {
            ReceiveTransferKind::Directory
        } else {
            ReceiveTransferKind::File
        };
        let quick_tip = if is_dir {
            Text::DownloadThisFolder
        } else {
            Text::DownloadFile
        };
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
            .child(
                Button::new(("rx-quick-dl", index), "")
                    .icon(Icon::Download)
                    .style(ButtonStyle::Ghost)
                    .compact()
                    .disabled(!can_download)
                    .tooltip(locale.text(quick_tip))
                    .on_press(cx.listener(move |this, (), _, cx| {
                        this.start_entry_quick_download(
                            session_id_dl.clone(),
                            quick_path.clone(),
                            quick_name.clone(),
                            quick_kind,
                            cx,
                        );
                    })),
            )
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
