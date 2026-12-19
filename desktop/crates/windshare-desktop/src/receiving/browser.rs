use super::{
    browser_table as table,
    state::{
        EntryTransferBadge, LONG_TITLE_TOOLTIP_COLUMNS, PageSelectionView, SelectionSummary,
        content_path_text, display_width_columns, host_entry_transfer_badges,
    },
    transfer_dock::{
        CompletedScopeMatch, EXPLORER_FOOTER_HEIGHT, ShareTransferDock, completed_scope_match,
        matching_resumable_transfers, select_share_transfer_dock,
    },
};
use crate::{
    desktop::Desktop,
    localization::{Language, Text, language},
    model::Action,
    preferences::DownloadDirectorySettings,
};
use gpui::{Div, Window, div, prelude::*, px};
use std::{collections::HashMap, sync::Arc};
use windshare_host::{
    BrowseLoading, Model, ReceiveConnectivity, ReceiveEntry, ReceivePageError, ReceiveSession,
    ReceiveSessionState,
};
use windshare_ui::{
    Button, ButtonStyle, COMPACT_WIDTH, Icon, Theme, Tone, column, icon, row, text_tooltip,
};

#[cfg(test)]
#[path = "browser_tests.rs"]
mod tests;

pub(super) struct ExplorerScope<'a> {
    pub model: &'a Arc<Model>,
    pub session: &'a ReceiveSession,
    pub selection_summary: SelectionSummary,
    pub page_selection: PageSelectionView,
    pub host_badges: HashMap<&'a str, EntryTransferBadge>,
    pub inline_loading: Option<&'a BrowseLoading>,
}

#[derive(Clone, Copy, Debug)]
pub(super) struct ExplorerLiveCapabilities {
    pub can_browse: bool,
    pub can_download: bool,
    pub is_loading_page: bool,
}

impl ExplorerLiveCapabilities {
    const fn from_session(session: &ReceiveSession) -> Self {
        Self {
            can_browse: session.can_browse(),
            can_download: session.can_download(),
            is_loading_page: session.is_loading_page(),
        }
    }
}

/// Validates that a click captured against `rendered` still targets the same
/// active session, directory, and page so in-flight navigation cannot misdirect
/// row-index actions to entries on a newly arrived page.
pub(super) fn resolve_rendered_page<'a>(
    rendered: &'a ReceiveSession,
    current: &ReceiveSession,
) -> Option<&'a ReceiveSession> {
    (current.session_id == rendered.session_id
        && current.current_directory == rendered.current_directory
        && current.page_index == rendered.page_index)
        .then_some(rendered)
}

/// Resolves the visually clicked entry from the immutable `rendered` snapshot
/// rather than re-indexing `current.entries`, so a same-page refresh that
/// reorders rows still targets the exact entry the user clicked.
pub(super) fn resolve_rendered_entry<'a>(
    rendered: &'a ReceiveSession,
    current: &ReceiveSession,
    index: usize,
) -> Option<&'a ReceiveEntry> {
    resolve_rendered_page(rendered, current)?.entries.get(index)
}

pub(super) struct FooterScope {
    pub summary: super::state::SelectionSummary,
    pub in_subdir: bool,
    pub scope_path: Option<String>,
    pub completed_scope: CompletedScopeMatch,
}

enum ExplorerFooterMode<'a> {
    Selection,
    Transfer(ShareTransferDock<'a>),
    Idle,
    Hidden,
}

impl Desktop {
    fn log_stale_explorer_click(
        action: &'static str,
        rendered: &ReceiveSession,
        current: &ReceiveSession,
    ) {
        tracing::debug!(
            event = "desktop.receive_explorer_stale_click_ignored",
            action,
            session_id = %rendered.session_id,
            rendered_dir = %rendered.current_directory,
            rendered_page = rendered.page_index,
            current_session_id = %current.session_id,
            current_dir = %current.current_directory,
            current_page = current.page_index,
        );
    }

    pub(super) fn resolve_live_rendered_page<'a>(
        &self,
        snapshot: &'a Model,
        action: &'static str,
        cx: &Context<Self>,
    ) -> Option<(&'a ReceiveSession, ExplorerLiveCapabilities)> {
        let rendered = snapshot.receive_session.as_ref()?;
        let (_, current) = self.active_native_explorer_session(cx)?;
        if let Some(page) = resolve_rendered_page(rendered, current) {
            return Some((page, ExplorerLiveCapabilities::from_session(current)));
        }
        Self::log_stale_explorer_click(action, rendered, current);
        None
    }

    pub(super) fn resolve_live_rendered_entry<'a>(
        &self,
        snapshot: &'a Model,
        index: usize,
        action: &'static str,
        cx: &Context<Self>,
    ) -> Option<(
        &'a ReceiveSession,
        &'a ReceiveEntry,
        ExplorerLiveCapabilities,
    )> {
        let rendered = snapshot.receive_session.as_ref()?;
        let (_, current) = self.active_native_explorer_session(cx)?;
        if let Some(entry) = resolve_rendered_entry(rendered, current, index) {
            return Some((
                rendered,
                entry,
                ExplorerLiveCapabilities::from_session(current),
            ));
        }
        Self::log_stale_explorer_click(action, rendered, current);
        None
    }

    pub(super) fn native_explorer_view(
        &self,
        theme: Theme,
        model: &Arc<Model>,
        session: &ReceiveSession,
        window: &Window,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        let title = session.current_directory_display_name().map_or_else(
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
        let inline_loading = session
            .browse_loading
            .as_ref()
            .filter(|_| self.receive_ui.browse_loading_visible() && !session.entries.is_empty());
        let summary = self.receive_ui.selection_summary();
        let page_selection = self.receive_ui.resolve_session_page_selection(session);
        let scope = ExplorerScope {
            model,
            session,
            selection_summary: summary,
            page_selection,
            host_badges: host_entry_transfer_badges(model, session),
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
        let footer_mode = if !summary.is_empty() {
            ExplorerFooterMode::Selection
        } else if let Some(active_dock) = dock {
            ExplorerFooterMode::Transfer(active_dock)
        } else if session.is_root_permanently_unavailable() {
            ExplorerFooterMode::Hidden
        } else {
            ExplorerFooterMode::Idle
        };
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
                    .px(px(table::GUTTER))
                    .pt(px(18.))
                    .pb(px(12.))
                    .gap(px(10.))
                    .border_b_1()
                    .border_color(theme.border())
                    .child(Self::native_session_topbar(theme, session, Some(title), cx))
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
                col.child(Self::explorer_list_header(theme, &scope, window, cx))
            })
            .child(Self::explorer_entry_list(theme, &scope, window, cx))
            .when_some(
                match footer_mode {
                    ExplorerFooterMode::Transfer(active_dock) => {
                        let compact = window.viewport_size().width < px(COMPACT_WIDTH);
                        Some(self.explorer_transfer_bar(
                            theme,
                            session,
                            &active_dock,
                            &footer_scope,
                            compact,
                            cx,
                        ))
                    }
                    ExplorerFooterMode::Selection | ExplorerFooterMode::Idle => {
                        Some(self.explorer_footer(theme, session, &footer_scope, cx))
                    }
                    ExplorerFooterMode::Hidden => None,
                },
                gpui::ParentElement::child,
            )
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
        let directory = title.is_some();
        let can_refresh = session.can_refresh_page();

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
                    .child(theme.badge(locale.text(status_text), status_tone))
                    .when_some(policy_or_route, |el, (label, tone)| {
                        el.child(theme.badge(locale.text(label), tone))
                    }),
            )
            .child(
                row()
                    .gap(px(6.))
                    .flex_shrink_0()
                    .when(directory, |el| {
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
                        let label = crumb.display_name().map_or_else(
                            || locale.text(Text::SharedFiles).to_owned(),
                            Language::safe_display_name,
                        );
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
        error: &ReceivePageError,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        let session_id = session.session_id.clone();
        let action = if error.retryable {
            Button::new("retry-browse-page", locale.text(Text::Retry))
                .icon(Icon::Refresh)
                .style(ButtonStyle::Secondary)
                .compact()
                .disabled(!session.can_browse())
                .on_press(cx.listener(move |this, (), _, cx| {
                    this.retry_native_browse(session_id.clone(), cx);
                }))
        } else {
            Button::new("dismiss-browse-page-error", "")
                .icon(Icon::Close)
                .style(ButtonStyle::Quiet)
                .compact()
                .tooltip(locale.text(Text::CloseNotice))
                .on_press(cx.listener(move |this, (), _, cx| {
                    this.dismiss_native_page_error(session_id.clone(), cx);
                }))
        };
        row()
            .justify_between()
            .gap(px(12.))
            .px(px(14.))
            .py(px(10.))
            .rounded(px(12.))
            .bg(Tone::Rose.surface(theme))
            .child(
                theme
                    .label(locale.browse_page_error_banner(error), 14.)
                    .text_color(Tone::Rose.text(theme))
                    .flex_1(),
            )
            .child(action)
    }

    pub(super) fn explorer_pagination_inline(
        theme: Theme,
        session: &ReceiveSession,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        let can_browse = session.can_browse();
        let prev_session = session.session_id.clone();
        let next_session = session.session_id.clone();
        let prev_page = session.page_index.saturating_sub(1);
        let next_page = session.page_index.saturating_add(1);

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
                div().px(px(6.)).child(
                    theme.caption(locale.page_label(session.page_index, session.page_count)),
                ),
            )
            .child(
                Button::new("rx-next-page", "")
                    .icon(Icon::Arrow)
                    .style(ButtonStyle::Ghost)
                    .compact()
                    .tooltip(locale.text(Text::NextPage))
                    .disabled(!can_browse || !session.has_more() || session.is_loading_page())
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
        let scope_name = session.current_directory_display_name().map(str::to_owned);

        let (primary_label, primary_icon, primary_style) = if !summary.is_empty() {
            (
                locale.receive_selection_action(summary.folders, summary.files, summary.excluded),
                Icon::Download,
                ButtonStyle::Primary,
            )
        } else if footer.in_subdir {
            (
                locale.text(Text::ReceiveCurrentFolder).to_owned(),
                Icon::Download,
                ButtonStyle::Primary,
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
            .min_h(px(EXPLORER_FOOTER_HEIGHT))
            .justify_between()
            .flex_wrap()
            .gap(px(12.))
            .px(px(table::GUTTER))
            .py(px(14.))
            .border_t_1()
            .border_color(theme.border())
            .bg(theme.surface())
            .child(Self::save_folder_picker("explorer-save-folder", cx))
            .child(
                row()
                    .max_w_full()
                    .flex_wrap()
                    .justify_end()
                    .gap(px(8.))
                    .when(!summary.is_empty(), |el| {
                        el.child(
                            Button::new("clear-rx-selection", locale.text(Text::ClearSelection))
                                .style(ButtonStyle::Ghost)
                                .compact()
                                .on_press(cx.listener(|this, (), _, cx| {
                                    this.receive_ui.clear_selection();
                                    this.feedback.selection_edited();
                                    cx.notify();
                                })),
                        )
                    })
                    .child(
                        Button::new("receive-primary-action", primary_label)
                            .icon(primary_icon)
                            .style(primary_style)
                            .large()
                            .max_width(gpui::relative(1.))
                            .disabled(!can_download)
                            .focus_handle(&self.primary_focus)
                            .on_press(cx.listener(move |this, (), window, cx| {
                                this.download_explorer_selection(
                                    session_id.clone(),
                                    scope_path.clone(),
                                    scope_name.clone(),
                                    window,
                                    cx,
                                );
                            })),
                    ),
            )
    }

    pub(super) fn save_folder_picker(id: &'static str, cx: &Context<Self>) -> Button {
        const MAX_PICKER_WIDTH: f32 = 240.;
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
        .max_width(px(MAX_PICKER_WIDTH))
        .trailing_icon(Icon::ChevronDown)
        .tooltip(tooltip)
    }
}
