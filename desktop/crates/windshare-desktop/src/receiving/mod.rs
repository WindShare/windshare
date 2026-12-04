mod actions;
mod browser;
mod browser_rows;
mod preview;
mod preview_controller;
mod preview_lightbox;
mod preview_model;
mod preview_view;
mod single_file;
mod state;
mod transfer_dock;

#[cfg(test)]
#[path = "stage_tests.rs"]
mod stage_tests;

pub use state::{
    LONG_NAME_TOOLTIP_COLUMNS, LONG_TITLE_TOOLTIP_COLUMNS, PendingResumeTarget, ReceiveUiState,
    content_path_text, display_width_columns, file_icon_for_name, short_folder_name,
};

use crate::{
    desktop::Desktop,
    layout::{FlowLayout, MAX_PAGE_WIDTH, page_gutter},
    live::Runtime,
    localization::{Text, language},
    model::{Action, Page, SettingsSection},
    motion::{SpiritMood, scaled_spirit},
    preferences::{ReceiveConnectivityPreference, ReceiveConnectivitySettings},
};
use gpui::{Animation, AnimationExt, Context, Div, Window, div, ease_out_quint, prelude::*, px};
use std::time::Duration;
use windshare_host::{Model, ReceiveSession, ReceiveSessionState, ReceiveTransfer};
use windshare_ui::{Button, ButtonStyle, COMPACT_WIDTH, Icon, Theme, Tone, column, icon, row};

const LINK_BAR_MAX_WIDTH: f32 = 680.;
const SINGLE_FILE_CARD_MAX_WIDTH: f32 = 760.;
const TERMINAL_CARD_MAX_WIDTH: f32 = 540.;
const RECEIVE_TITLE_HEIGHT: f32 = 36.;

/// Single source of truth for routing the Receive workspace across session lifecycle
/// states so the explorer-shell wrapper and inner stage view can never drift apart.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum NativeReceiveStage {
    LinkEntry { needs_key: bool },
    Connecting { reconnecting: bool },
    SingleFile,
    Explorer,
    Terminal { stopped: bool },
}

fn classify_native_receive_stage(session: Option<&ReceiveSession>) -> NativeReceiveStage {
    let Some(session) = session else {
        return NativeReceiveStage::LinkEntry { needs_key: false };
    };
    let has_browse_data =
        session.root_loaded || session.page_error.is_some() || !session.entries.is_empty();
    match session.state {
        ReceiveSessionState::NeedsKey => NativeReceiveStage::LinkEntry { needs_key: true },
        ReceiveSessionState::Connecting => NativeReceiveStage::Connecting {
            reconnecting: false,
        },
        ReceiveSessionState::Failed => NativeReceiveStage::Terminal { stopped: false },
        ReceiveSessionState::Stopped => {
            if session.single_file.is_some() {
                NativeReceiveStage::SingleFile
            } else if !session.entries.is_empty() {
                NativeReceiveStage::Explorer
            } else {
                NativeReceiveStage::Terminal { stopped: true }
            }
        }
        ReceiveSessionState::Connected | ReceiveSessionState::Reconnecting => {
            if session.single_file.is_some() {
                NativeReceiveStage::SingleFile
            } else if has_browse_data {
                NativeReceiveStage::Explorer
            } else {
                NativeReceiveStage::Connecting {
                    reconnecting: session.state == ReceiveSessionState::Reconnecting,
                }
            }
        }
    }
}

impl Desktop {
    pub fn receive_workspace_page(&self, window: &Window, cx: &Context<Self>) -> Div {
        let theme = Theme::current(window, cx);
        let compact = window.viewport_size().width < px(COMPACT_WIDTH);
        let layout = FlowLayout::for_window(window);
        let gutter = px(page_gutter(compact));
        let notices = self.workspace_notices(theme, self.workspace_rendered_config_failure(cx), cx);

        if let Some((model, session)) = self.active_native_explorer_session(cx) {
            return column()
                .flex_1()
                .min_h_0()
                .items_center()
                .px(gutter)
                .pt(px(if compact { 12. } else { 18. }))
                .pb(px(if compact { 16. } else { 20. }))
                .child(
                    column()
                        .flex_1()
                        .min_h_0()
                        .w_full()
                        .max_w(px(MAX_PAGE_WIDTH))
                        .gap(px(12.))
                        .children(notices)
                        .child(
                            theme
                                .card()
                                .flex_1()
                                .min_h_0()
                                .rounded(px(22.))
                                .overflow_hidden()
                                .child(self.native_explorer_view(theme, model, session, cx)),
                        ),
                );
        }

        let content = if self.runtime.is_preview() {
            self.preview_receiving_content(theme, layout, cx)
        } else {
            self.native_receiving_content(theme, layout, cx)
        };
        let animated = content.with_animation(
            ("page-enter", Page::Receive as usize),
            Animation::new(Duration::from_millis(if cx.reduce_motion() {
                1
            } else {
                260
            }))
            .with_easing(ease_out_quint()),
            gpui::Styled::opacity,
        );

        column().flex_1().min_h_0().child(
            column()
                .id(("page-scroll", Page::Receive as usize))
                .overflow_y_scroll()
                .items_center()
                .flex_1()
                .min_h_0()
                .px(gutter)
                .pt(px(layout.page_top()))
                .pb(px(32.))
                .child(
                    column()
                        .w_full()
                        .max_w(px(MAX_PAGE_WIDTH))
                        .flex_1()
                        .justify_center()
                        .gap(px(20.))
                        .children(notices)
                        .child(animated),
                ),
        )
    }

    pub(super) fn active_native_explorer_session<'a>(
        &'a self,
        cx: &'a Context<Self>,
    ) -> Option<(&'a Model, &'a ReceiveSession)> {
        let Runtime::Native(session_runtime) = &self.runtime else {
            return None;
        };
        let model = session_runtime.model(cx);
        let session = model.receive_session.as_ref()?;
        (classify_native_receive_stage(Some(session)) == NativeReceiveStage::Explorer)
            .then_some((model.as_ref(), session))
    }

    pub(super) fn receive_link_action_row(
        &self,
        include_submit: bool,
        submit_disabled: bool,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        row()
            .w_full()
            .gap(px(10.))
            .child(div().flex_1().min_w_0().child(self.link_input.clone()))
            .child(
                Self::button(
                    "paste-link",
                    locale.text(Text::Paste),
                    Icon::Copy,
                    ButtonStyle::Secondary,
                    Action::PasteLink,
                    cx,
                )
                .large(),
            )
            .when(include_submit, |el| {
                el.child(
                    Self::button(
                        "open-link",
                        locale.text(Text::OpenShare),
                        Icon::Arrow,
                        ButtonStyle::Tinted(Tone::Lavender),
                        Action::OpenPreview,
                        cx,
                    )
                    .large()
                    .disabled(submit_disabled)
                    .focus_handle(&self.primary_focus),
                )
            })
    }

    fn native_receiving_content(
        &self,
        theme: Theme,
        layout: FlowLayout,
        cx: &Context<Self>,
    ) -> Div {
        let Runtime::Native(session_runtime) = &self.runtime else {
            return column();
        };
        let model = session_runtime.model(cx);
        let receive_session = model.receive_session.as_ref();
        match classify_native_receive_stage(receive_session) {
            NativeReceiveStage::LinkEntry { needs_key } => {
                self.native_link_entry(theme, model, needs_key, layout, cx)
            }
            NativeReceiveStage::Connecting { reconnecting } => {
                self.native_connecting_view(theme, reconnecting, layout, cx)
            }
            NativeReceiveStage::Terminal { stopped } => receive_session.map_or_else(
                || self.native_link_entry(theme, model, false, layout, cx),
                |session| self.native_session_terminal_view(theme, session, stopped, layout, cx),
            ),
            NativeReceiveStage::Explorer => receive_session.map_or_else(
                || self.native_link_entry(theme, model, false, layout, cx),
                |session| self.native_explorer_view(theme, model, session, cx),
            ),
            NativeReceiveStage::SingleFile => {
                let Some(session) = receive_session else {
                    return self.native_link_entry(theme, model, false, layout, cx);
                };
                let Some(single) = session.single_file.as_ref() else {
                    return self.native_explorer_view(theme, model, session, cx);
                };
                let inline = self.find_inline_single_file_transfer(model, session);
                theme
                    .card()
                    .w_full()
                    .max_w(px(SINGLE_FILE_CARD_MAX_WIDTH))
                    .mx_auto()
                    .rounded(px(22.))
                    .p(px(layout.panel_padding()))
                    .child(
                        self.native_single_file_view(
                            theme, model, session, single, inline, layout, cx,
                        ),
                    )
            }
        }
    }

    pub(super) fn find_inline_single_file_transfer<'a>(
        &self,
        model: &'a Model,
        session: &ReceiveSession,
    ) -> Option<&'a ReceiveTransfer> {
        if let Some(op_id) = self.receive_ui.inline_transfer_op.as_deref()
            && let Some(transfer) = model
                .receives
                .iter()
                .find(|transfer| transfer.operation_id == op_id)
        {
            return Some(transfer);
        }
        if session.share_instance.is_empty() {
            return None;
        }
        // Re-attach an active or in-session resumable transfer for this share so
        // reopening the same single-file link restores inline progress instead of
        // colliding with an already-running operation.
        model
            .receives
            .iter()
            .find(|transfer| {
                transfer.is_active()
                    && !transfer.retained
                    && transfer.share_instance == session.share_instance
            })
            .or_else(|| {
                model.receives.iter().find(|transfer| {
                    !transfer.retained
                        && (transfer.can_resume || transfer.can_redownload)
                        && transfer.share_instance == session.share_instance
                })
            })
    }

    pub(super) fn native_host_revision(&self, cx: &Context<Self>) -> u64 {
        match &self.runtime {
            Runtime::Native(session) => session.model(cx).revision,
            Runtime::Preview(_) => 0,
        }
    }

    pub(super) fn is_native_entry_downloading(
        &self,
        canonical_path: &str,
        cx: &Context<Self>,
    ) -> bool {
        match &self.runtime {
            Runtime::Native(session) => {
                let model = session.model(cx);
                model
                    .receive_session
                    .as_ref()
                    .is_some_and(|receive_session| {
                        self.receive_ui
                            .is_entry_downloading(model, receive_session, canonical_path)
                    })
            }
            Runtime::Preview(_) => false,
        }
    }

    fn native_link_entry(
        &self,
        theme: Theme,
        model: &Model,
        needs_key: bool,
        layout: FlowLayout,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        let error_text = model
            .receive_open_error
            .as_ref()
            .map(|failure| locale.receive_open_error(failure));
        let link_empty = self.link_input.read(cx).value().trim().is_empty();
        let key_empty = needs_key && self.receive_ui.key_input.read(cx).value().trim().is_empty();
        let disabled = model.receive_open_pending
            || self.runtime.selection_disabled(cx)
            || link_empty
            || key_empty;
        let pending_resume = self.receive_ui.pending_resume.as_ref();
        let pending_resume_count = if pending_resume.is_some() {
            0
        } else {
            model
                .receives
                .iter()
                .filter(|transfer| transfer.needs_link && !transfer.is_active())
                .count()
        };
        let connectivity = cx.global::<ReceiveConnectivitySettings>().choice;

        column()
            .w_full()
            .items_center()
            .child(scaled_spirit(
                "receive-link-spirit",
                SpiritMood::Idle,
                Tone::Lavender,
                layout.scene_scale(),
                cx.reduce_motion(),
            ))
            .child(
                theme
                    .heading(locale.text(Text::StartWithLink), 26.)
                    .line_height(px(RECEIVE_TITLE_HEIGHT))
                    .mb(px(24.)),
            )
            .child(
                column()
                    .w_full()
                    .max_w(px(LINK_BAR_MAX_WIDTH))
                    .gap(px(12.))
                    .when_some(pending_resume, |col, target| {
                        col.child(Self::pending_resume_guide_strip(theme, target, cx))
                    })
                    .child(self.receive_link_action_row(!needs_key, disabled, cx))
                    .when(needs_key, |col| {
                        col.child(
                            column()
                                .gap(px(8.))
                                .pt(px(4.))
                                .child(
                                    row()
                                        .justify_between()
                                        .gap(px(8.))
                                        .child(
                                            theme.caption(locale.text(Text::DecryptionKeyPrompt)),
                                        )
                                        .child(
                                            Self::button(
                                                "cancel-needs-key",
                                                locale.text(Text::Cancel),
                                                Icon::Close,
                                                ButtonStyle::Quiet,
                                                Action::ResetReceive,
                                                cx,
                                            )
                                            .compact(),
                                        ),
                                )
                                .child(
                                    row()
                                        .w_full()
                                        .gap(px(10.))
                                        .child(
                                            div()
                                                .flex_1()
                                                .min_w_0()
                                                .child(self.receive_ui.key_input.clone()),
                                        )
                                        .child(
                                            Self::button(
                                                "paste-key",
                                                locale.text(Text::Paste),
                                                Icon::Copy,
                                                ButtonStyle::Secondary,
                                                Action::PasteKey,
                                                cx,
                                            )
                                            .large(),
                                        )
                                        .child(
                                            Self::button(
                                                "open-link",
                                                locale.text(Text::OpenShare),
                                                Icon::Arrow,
                                                ButtonStyle::Tinted(Tone::Lavender),
                                                Action::OpenPreview,
                                                cx,
                                            )
                                            .large()
                                            .disabled(disabled)
                                            .focus_handle(&self.primary_focus),
                                        ),
                                ),
                        )
                    })
                    .when_some(error_text, |col, message| {
                        col.child(
                            theme
                                .label(message, 14.)
                                .line_height(px(22.))
                                .text_color(Tone::Rose.text(theme)),
                        )
                    }),
            )
            .when_some(
                Self::receive_entry_context_hints(theme, pending_resume_count, connectivity, cx),
                gpui::ParentElement::child,
            )
    }

    fn pending_resume_guide_strip(
        theme: Theme,
        target: &PendingResumeTarget,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        let label = locale.resume_guide_banner(&target.name, target.saved_bytes);
        row()
            .justify_between()
            .gap(px(10.))
            .pl(px(14.))
            .pr(px(6.))
            .py(px(6.))
            .rounded(px(12.))
            .bg(Tone::Lavender.surface(theme))
            .child(
                row()
                    .gap(px(8.))
                    .flex_1()
                    .min_w_0()
                    .child(icon(Icon::Play, 15.).text_color(Tone::Lavender.text(theme)))
                    .child(
                        theme
                            .label(label, 14.)
                            .text_color(Tone::Lavender.text(theme))
                            .flex_1()
                            .min_w_0()
                            .truncate(),
                    ),
            )
            .child(
                Button::new("dismiss-resume-guide", "")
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

    fn receive_entry_context_hints(
        theme: Theme,
        pending_resume_count: usize,
        connectivity: ReceiveConnectivityPreference,
        cx: &Context<Self>,
    ) -> Option<Div> {
        let non_default_mode = match connectivity {
            ReceiveConnectivityPreference::Auto => None,
            ReceiveConnectivityPreference::P2pOnly => Some(Text::ReceiveConnectionP2pOnly),
            ReceiveConnectivityPreference::RelayOnly => Some(Text::ReceiveConnectionRelayOnly),
        };
        if pending_resume_count == 0 && non_default_mode.is_none() {
            return None;
        }
        let locale = language(cx);
        Some(
            row()
                .flex_wrap()
                .justify_center()
                .gap(px(10.))
                .pt(px(20.))
                .when_some(non_default_mode, |el, mode_text| {
                    el.child(
                        Self::button(
                            "receive-connectivity-hint",
                            locale.text(mode_text),
                            Icon::Sliders,
                            ButtonStyle::Quiet,
                            Action::SettingsSection(SettingsSection::Network),
                            cx,
                        )
                        .compact(),
                    )
                })
                .when(pending_resume_count > 0, |el| {
                    el.child(
                        row()
                            .gap(px(8.))
                            .pl(px(12.))
                            .pr(px(4.))
                            .py(px(2.))
                            .rounded(px(10.))
                            .bg(theme.inset())
                            .child(icon(Icon::Activity, 15.).text_color(Tone::Lavender.text(theme)))
                            .child(theme.caption(locale.pending_resume_hint(pending_resume_count)))
                            .child(
                                Self::button(
                                    "entry-view-transfers",
                                    locale.text(Text::ViewTransfers),
                                    Icon::Arrow,
                                    ButtonStyle::Quiet,
                                    Action::Navigate(Page::Transfers),
                                    cx,
                                )
                                .compact(),
                            ),
                    )
                }),
        )
    }

    fn native_connecting_view(
        &self,
        theme: Theme,
        reconnecting: bool,
        layout: FlowLayout,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        let (title, detail, tone) = if reconnecting {
            (
                Text::Reconnecting,
                Text::ReconnectingSenderDetail,
                Tone::Peach,
            )
        } else {
            (Text::OpeningShare, Text::ConnectingSecurely, Tone::Lavender)
        };
        column()
            .items_center()
            .gap(px(18.))
            .child(scaled_spirit(
                "receive-connecting-spirit",
                SpiritMood::Receiving,
                tone,
                layout.scene_scale(),
                cx.reduce_motion(),
            ))
            .child(theme.heading(locale.text(title), 26.))
            .child(
                theme
                    .label(locale.text(detail), 16.)
                    .text_color(theme.muted_text()),
            )
            .child(
                Self::button(
                    "cancel-open",
                    locale.text(Text::Cancel),
                    Icon::Close,
                    ButtonStyle::Ghost,
                    Action::ResetReceive,
                    cx,
                )
                .compact()
                .focus_handle(&self.primary_focus),
            )
    }

    fn native_session_terminal_view(
        &self,
        theme: Theme,
        session: &ReceiveSession,
        stopped: bool,
        layout: FlowLayout,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        let (title, tone) = if stopped {
            (Text::ShareEnded, Tone::Neutral)
        } else {
            (Text::ConnectionFailed, Tone::Rose)
        };
        let detail = if stopped {
            locale.text(Text::ShareEndedDetail).to_owned()
        } else {
            session
                .error
                .as_ref()
                .map_or_else(String::new, |error| locale.failure_message(error))
        };

        let another_link = Self::button(
            "terminal-another-link",
            locale.text(Text::AnotherLink),
            Icon::Link,
            ButtonStyle::Secondary,
            Action::ResetReceive,
            cx,
        );
        let another_link = if stopped {
            another_link.focus_handle(&self.primary_focus)
        } else {
            another_link
        };

        theme
            .card()
            .w_full()
            .max_w(px(TERMINAL_CARD_MAX_WIDTH))
            .mx_auto()
            .rounded(px(22.))
            .p(px(layout.panel_padding()))
            .items_center()
            .gap(px(16.))
            .child(theme.icon_tile(Icon::Alert, tone, 56.))
            .child(theme.heading(locale.text(title), 24.))
            .when(!detail.is_empty(), |col| {
                col.child(
                    theme
                        .label(detail, 15.)
                        .text_color(theme.muted_text())
                        .text_center()
                        .max_w(px(460.)),
                )
            })
            .child(
                row()
                    .gap(px(12.))
                    .pt(px(6.))
                    .when(!stopped, |el| {
                        el.child(
                            Self::button(
                                "retry-open-link",
                                locale.text(Text::Retry),
                                Icon::Refresh,
                                ButtonStyle::Primary,
                                Action::OpenPreview,
                                cx,
                            )
                            .focus_handle(&self.primary_focus),
                        )
                    })
                    .child(another_link),
            )
    }
}
