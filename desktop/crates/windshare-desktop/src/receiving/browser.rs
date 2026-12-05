use super::{
    preview_model::can_preview_entry,
    state::{
        EntrySelectionState, EntryTransferBadge, LONG_TITLE_TOOLTIP_COLUMNS, SelectionSummary,
        content_path_text, display_width_columns, host_entry_transfer_badges,
    },
    transfer_dock::{
        CompletedScopeMatch, completed_scope_match, matching_resumable_transfers,
        select_share_transfer_dock,
    },
};
use crate::{
    desktop::Desktop,
    localization::{Language, Text, language},
    model::Action,
    preferences::DownloadDirectorySettings,
};
use gpui::{Div, Role, Window, div, prelude::*, px};
use std::collections::HashMap;
use windshare_host::{
    BrowseLoading, Model, ReceiveConnectivity, ReceiveSession, ReceiveSessionState,
};
use windshare_ui::{Button, ButtonStyle, Icon, Theme, Tone, column, icon, row, text_tooltip};

/// Compact icon-only `Button` width: 9px padding each side + 18px icon + 2px border.
pub(super) const ICON_ACTION_WIDTH: f32 = 38.;
pub(super) const ACTION_BUTTON_GAP: f32 = 4.;
pub(super) const SIZE_COLUMN_WIDTH: f32 = 88.;

pub(super) struct ExplorerScope<'a> {
    pub model_revision: u64,
    pub session: &'a ReceiveSession,
    pub ancestry: &'a [String],
    pub selection_summary: SelectionSummary,
    pub host_badges: HashMap<&'a str, EntryTransferBadge>,
    pub has_previewable_entry: bool,
    pub inline_loading: Option<&'a BrowseLoading>,
}

struct FooterScope {
    summary: super::state::SelectionSummary,
    in_subdir: bool,
    scope_path: Option<String>,
    completed_scope: CompletedScopeMatch,
}

impl Desktop {
    pub(super) fn native_explorer_view(
        &self,
        theme: Theme,
        model: &Model,
        session: &ReceiveSession,
        window: &Window,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        let title = session.current_directory_name().map_or_else(
            || locale.text(Text::SharedFiles).to_owned(),
            Language::safe_display_name,
        );
        let dock = select_share_transfer_dock(model, session, |op_id| {
            self.receive_ui.is_dock_transfer_dismissed(op_id)
        });
        let excluded_ops: &[&str] = dock
            .as_ref()
            .map_or(&[], |item| item.represented_ops.as_slice());
        let preferred_op = self
            .receive_ui
            .pending_resume
            .as_ref()
            .map(|target| target.operation_id.as_str());
        // Exclude both dock-represented and dock-dismissed transfers so hiding a paused
        // summary from the bottom dock never rebounds it into the top resume banner.
        let retained = matching_resumable_transfers(model, session, preferred_op, |op_id| {
            excluded_ops.contains(&op_id) || self.receive_ui.is_dock_transfer_dismissed(op_id)
        });
        let guided_match = preferred_op
            .is_some_and(|op| retained.first().is_some_and(|item| item.operation_id == op));
        let mismatch = self.pending_resume_mismatch(session);
        let ancestry = session.ancestry_ids();
        let has_previewable_entry =
            session.can_download() && session.entries.iter().any(can_preview_entry);
        let inline_loading = session
            .browse_loading
            .as_ref()
            .filter(|_| self.receive_ui.browse_loading_visible() && !session.entries.is_empty());
        let summary = self.receive_ui.selection_summary();
        let scope = ExplorerScope {
            model_revision: model.revision,
            session,
            ancestry: &ancestry,
            selection_summary: summary,
            host_badges: host_entry_transfer_badges(model, session),
            has_previewable_entry,
            inline_loading,
        };
        let in_subdir = session.is_in_subdirectory();
        let scope_path = in_subdir
            .then(|| session.current_canonical_path())
            .flatten();
        let completed_scope = if summary.is_empty() {
            dock.as_ref()
                .map_or(CompletedScopeMatch::None, |active_dock| {
                    completed_scope_match(active_dock.primary, scope_path.as_deref())
                })
        } else {
            CompletedScopeMatch::None
        };
        let dock_emphasizes_open = completed_scope != CompletedScopeMatch::None;
        let footer_scope = FooterScope {
            summary,
            in_subdir,
            scope_path,
            completed_scope,
        };
        let show_inline_error = session
            .page_error
            .as_ref()
            .filter(|_| !session.entries.is_empty());
        let show_reconnecting = session.state == ReceiveSessionState::Reconnecting;
        let show_stopped = session.state == ReceiveSessionState::Stopped;

        column()
            .flex_1()
            .min_h_0()
            .child(
                column()
                    .relative()
                    .flex_shrink_0()
                    .px(px(22.))
                    .pt(px(18.))
                    .pb(px(12.))
                    .gap(px(10.))
                    .border_b_1()
                    .border_color(theme.border())
                    .child(Self::native_session_topbar(
                        theme,
                        session,
                        Some(title),
                        true,
                        cx,
                    ))
                    .when(session.breadcrumbs.len() > 1, |col| {
                        col.child(Self::explorer_breadcrumbs(theme, session, cx))
                    })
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
                            false,
                            guided_match,
                            guided_match.then_some(&self.receive_ui.resume_focus),
                            cx,
                        ),
                        gpui::ParentElement::child,
                    )
                    .when_some(show_inline_error, |col, error| {
                        col.child(Self::explorer_page_error(theme, session, error, cx))
                    })
                    .when(inline_loading.is_some(), |col| {
                        col.child(
                            theme
                                .indeterminate_hairline(Tone::Lavender, cx.reduce_motion())
                                .absolute()
                                .left_0()
                                .right_0()
                                .bottom_0(),
                        )
                    }),
            )
            .when(!session.entries.is_empty(), |col| {
                col.child(self.explorer_list_header(theme, &scope, cx))
            })
            .child(self.explorer_entry_list(theme, &scope, window, cx))
            .when_some(dock.as_ref(), |col, active_dock| {
                col.child(Self::explorer_transfer_dock(
                    theme,
                    active_dock,
                    dock_emphasizes_open,
                    cx,
                ))
            })
            .child(self.explorer_footer(theme, session, &footer_scope, cx))
    }

    pub(super) fn session_stopped_banner(theme: Theme, cx: &Context<Self>) -> Div {
        let locale = language(cx);
        row()
            .gap(px(8.))
            .px(px(14.))
            .py(px(8.))
            .rounded(px(12.))
            .bg(theme.inset())
            .child(icon(Icon::Alert, 15.).text_color(theme.muted_text()))
            .child(theme.caption(locale.text(Text::ShareEndedDetail)))
    }

    pub(super) fn session_reconnecting_banner(theme: Theme, cx: &Context<Self>) -> Div {
        let locale = language(cx);
        column()
            .gap(px(8.))
            .px(px(14.))
            .py(px(10.))
            .rounded(px(12.))
            .bg(Tone::Peach.surface(theme))
            .child(
                row()
                    .gap(px(8.))
                    .child(icon(Icon::Refresh, 15.).text_color(Tone::Peach.text(theme)))
                    .child(
                        theme
                            .label(locale.text(Text::ReconnectingSenderDetail), 14.)
                            .text_color(Tone::Peach.text(theme)),
                    ),
            )
            .child(theme.indeterminate_progress(Tone::Peach, cx.reduce_motion()))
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
            && !session.is_loading_page();

        let policy_or_route = match session.connectivity {
            Some(ReceiveConnectivity::RelayOnly) => {
                Some((Text::ReceiveConnectionRelayOnly, Tone::Neutral))
            }
            Some(ReceiveConnectivity::P2pOnly) => {
                Some((Text::ReceiveConnectionP2pOnly, Tone::Mint))
            }
            _ => session.content_path.map(content_path_text),
        };

        row()
            .justify_between()
            .gap(px(12.))
            .child(
                row()
                    .flex_1()
                    .min_w_0()
                    .gap(px(10.))
                    .when_some(title, |el, heading| {
                        let long = display_width_columns(&heading) > LONG_TITLE_TOOLTIP_COLUMNS;
                        el.child(
                            theme
                                .heading(heading.clone(), 20.)
                                .id("rx-session-title")
                                .min_w_0()
                                .truncate()
                                .when(long, |node| node.tooltip(text_tooltip(heading))),
                        )
                    })
                    .child(
                        theme
                            .badge(locale.text(status_text), status_tone)
                            .flex_shrink_0(),
                    )
                    .when_some(policy_or_route, |el, (label, tone)| {
                        el.child(theme.badge(locale.text(label), tone).flex_shrink_0())
                    }),
            )
            .child(
                row()
                    .gap(px(6.))
                    .flex_shrink_0()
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
        let summary = scope.selection_summary;
        let can_select = session.can_download();
        let entries = session.entries.clone();
        let parent_ancestry = scope.ancestry.to_vec();
        let actions_width = if scope.has_previewable_entry {
            ICON_ACTION_WIDTH.mul_add(2., ACTION_BUTTON_GAP)
        } else {
            ICON_ACTION_WIDTH
        };

        row()
            .flex_shrink_0()
            .gap(px(12.))
            .px(px(20.))
            .py(px(8.))
            .border_b_1()
            .border_color(theme.border())
            .bg(theme.inset().opacity(0.45))
            .child(
                div()
                    .id("rx-select-page")
                    .role(Role::CheckBox)
                    .aria_label(locale.text(Text::SelectPage))
                    .aria_selected(page_state == EntrySelectionState::Selected)
                    .flex_shrink_0()
                    .when(can_select, |el| {
                        el.cursor_pointer()
                            .on_click(cx.listener(move |this, _, _, cx| {
                                cx.stop_propagation();
                                this.receive_ui.toggle_page(&entries, &parent_ancestry);
                                cx.notify();
                            }))
                    })
                    .when(!can_select, |el| el.opacity(0.45))
                    .child(Self::checkbox_box(theme, page_state)),
            )
            .child(
                row()
                    .flex_1()
                    .min_w_0()
                    .gap(px(10.))
                    .child(
                        theme
                            .label(locale.text(Text::ColumnName), 13.)
                            .text_color(theme.muted_text()),
                    )
                    .when_some(scope.inline_loading, |el, loading| {
                        el.child(
                            theme
                                .label(locale.browse_loading_label(loading), 13.)
                                .text_color(Tone::Lavender.text(theme)),
                        )
                    })
                    .when(scope.inline_loading.is_none() && summary.is_empty(), |el| {
                        el.child(theme.caption(locale.directory_item_count(
                            session.entries.len(),
                            session.page_index > 0 || session.has_more,
                        )))
                    })
                    .when(
                        scope.inline_loading.is_none() && !summary.is_empty(),
                        |el| {
                            el.child(
                                theme
                                    .label(
                                        locale.selection_summary(
                                            summary.folders,
                                            summary.files,
                                            summary.excluded,
                                            summary.selected_file_bytes,
                                        ),
                                        13.,
                                    )
                                    .text_color(Tone::Lavender.text(theme)),
                            )
                        },
                    ),
            )
            .child(
                div()
                    .w(px(SIZE_COLUMN_WIDTH))
                    .flex()
                    .justify_end()
                    .flex_shrink_0()
                    .child(
                        theme
                            .label(locale.text(Text::ColumnSize), 13.)
                            .text_color(theme.muted_text()),
                    ),
            )
            .child(div().w(px(actions_width)).flex_shrink_0())
    }

    fn explorer_breadcrumbs(theme: Theme, session: &ReceiveSession, cx: &Context<Self>) -> Div {
        let locale = language(cx);
        let can_browse = session.can_browse();
        let last_idx = session.breadcrumbs.len().saturating_sub(1);
        let parent_idx = session.breadcrumbs.len().saturating_sub(2);
        let parent_session = session.session_id.clone();
        row()
            .flex_wrap()
            .gap(px(2.))
            .child(
                Button::new("rx-parent-dir", "")
                    .icon(Icon::ArrowLeft)
                    .style(ButtonStyle::Ghost)
                    .compact()
                    .tooltip(locale.text(Text::ParentFolder))
                    .disabled(!can_browse || session.is_loading_page())
                    .on_press(cx.listener(move |this, (), window, cx| {
                        this.browse_native_breadcrumb(
                            parent_session.clone(),
                            parent_idx,
                            window,
                            cx,
                        );
                    })),
            )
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
                            .gap(px(2.))
                            .when(index > 0, |el| {
                                el.child(icon(Icon::Chevron, 14.).text_color(theme.muted_text()))
                            })
                            .child(
                                Button::new(("crumb", index), label)
                                    .compact()
                                    .style(ButtonStyle::Ghost)
                                    .disabled(current || !can_browse || session.is_loading_page())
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
                    .disabled(!session.can_browse())
                    .on_press(cx.listener(move |this, (), _, cx| {
                        this.retry_native_browse(session_id.clone(), cx);
                    })),
            )
    }

    fn explorer_pagination_inline(
        theme: Theme,
        session: &ReceiveSession,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        let can_browse = session.can_browse();
        let prev_session = session.session_id.clone();
        let next_session = session.session_id.clone();
        let prev_page = session.page_index.saturating_sub(1);
        let next_page = session.page_index + 1;

        row()
            .gap(px(4.))
            .child(
                Button::new("rx-prev-page", "")
                    .icon(Icon::ArrowLeft)
                    .style(ButtonStyle::Ghost)
                    .compact()
                    .tooltip(locale.text(Text::PreviousPage))
                    .disabled(!can_browse || session.page_index == 0 || session.is_loading_page())
                    .on_press(cx.listener(move |this, (), window, cx| {
                        this.browse_native_page(prev_session.clone(), prev_page, false, window, cx);
                    })),
            )
            .child(
                div()
                    .px(px(6.))
                    .child(theme.caption(locale.page_label(session.page_index))),
            )
            .child(
                Button::new("rx-next-page", "")
                    .icon(Icon::Arrow)
                    .style(ButtonStyle::Ghost)
                    .compact()
                    .tooltip(locale.text(Text::NextPage))
                    .disabled(!can_browse || !session.has_more || session.is_loading_page())
                    .on_press(cx.listener(move |this, (), window, cx| {
                        this.browse_native_page(next_session.clone(), next_page, false, window, cx);
                    })),
            )
    }

    fn explorer_footer(
        &self,
        theme: Theme,
        session: &ReceiveSession,
        footer: &FooterScope,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        let session_id = session.session_id.clone();
        let can_download = session.can_download();
        let summary = footer.summary;
        let scope_path = footer.scope_path.clone();
        let scope_name = session.current_directory_name().map(str::to_owned);
        let has_pagination = session.page_index > 0 || session.has_more;

        let (primary_label, primary_icon, primary_style) = if !summary.is_empty() {
            (
                locale.receive_selection_action(summary.folders, summary.files, summary.excluded),
                Icon::Download,
                ButtonStyle::Primary,
            )
        } else if footer.completed_scope == CompletedScopeMatch::ExactScope {
            (
                locale.text(Text::Redownload).to_owned(),
                Icon::Refresh,
                ButtonStyle::Secondary,
            )
        } else if footer.in_subdir {
            let style = if footer.completed_scope == CompletedScopeMatch::WholeShare {
                ButtonStyle::Secondary
            } else {
                ButtonStyle::Primary
            };
            (
                locale.text(Text::ReceiveCurrentFolder).to_owned(),
                Icon::Download,
                style,
            )
        } else {
            (
                locale.text(Text::ReceiveAll).to_owned(),
                Icon::Download,
                ButtonStyle::Primary,
            )
        };

        row()
            .flex_shrink_0()
            .justify_between()
            .flex_wrap()
            .gap(px(12.))
            .px(px(22.))
            .py(px(14.))
            .border_t_1()
            .border_color(theme.border())
            .bg(theme.surface())
            .child(Self::save_folder_pill("explorer-save-folder", cx))
            .when(has_pagination, |el| {
                el.child(Self::explorer_pagination_inline(theme, session, cx))
            })
            .child(
                row()
                    .gap(px(8.))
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
                            .icon(primary_icon)
                            .style(primary_style)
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
