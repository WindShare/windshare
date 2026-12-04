mod browser;
mod preview;
mod single_file;
mod state;

pub use state::{ReceiveUiState, content_path_text, file_icon_for_name, short_folder_name};

use crate::{
    desktop::Desktop,
    layout::{FlowLayout, RECEIVE_STAGE_HEIGHT},
    live::Runtime,
    localization::{Text, language},
    model::{Action, Page},
    motion::{SpiritMood, reassurance, scaled_spirit},
    preferences::{DownloadDirectorySettings, ReceiveConnectivitySettings},
};
use gpui::{
    Context, Div, Focusable, FontWeight, PromptButton, PromptLevel, Window, div, prelude::*, px,
};
use std::path::Path;
use windshare_host::{
    Model, ReceiveBrowseInput, ReceiveDownloadInput, ReceiveOpenInput, ReceiveSelection,
    ReceiveSession, ReceiveSessionState, ReceiveTransfer, ReceiveTransferKind,
};
use windshare_ui::{ButtonStyle, Icon, Theme, Tone, column, row};

impl Desktop {
    pub fn receiving_page(&self, theme: Theme, layout: FlowLayout, cx: &Context<Self>) -> Div {
        let locale = language(cx);
        let content = if self.runtime.is_preview() {
            self.preview_receiving_content(theme, layout, cx)
        } else {
            self.native_receiving_content(theme, layout, cx)
        };
        column()
            .gap(px(22.))
            .child(
                theme
                    .card()
                    .rounded(px(24.))
                    .p(px(layout.panel_padding()))
                    .child(
                        column()
                            .min_h(px(RECEIVE_STAGE_HEIGHT))
                            .justify_center()
                            .child(content),
                    ),
            )
            .child(
                row()
                    .justify_center()
                    .flex_wrap()
                    .gap(px(24.))
                    .child(reassurance(
                        theme,
                        Icon::Shield,
                        locale.text(Text::PrivateFiles),
                    ))
                    .child(reassurance(
                        theme,
                        Icon::Download,
                        locale.text(Text::InspectBeforeReceive),
                    )),
            )
    }

    pub(super) fn receive_link_hero(theme: Theme, cx: &Context<Self>) -> Div {
        let locale = language(cx);
        row()
            .gap(px(20.))
            .justify_between()
            .child(
                column()
                    .gap(px(12.))
                    .flex_1()
                    .child(
                        theme
                            .heading(locale.text(Text::StartWithLink), 27.)
                            .line_height(px(36.)),
                    )
                    .child(
                        theme
                            .label(locale.text(Text::PasteLinkDetail), 16.)
                            .line_height(px(26.))
                            .text_color(theme.muted_text()),
                    ),
            )
            .child(scaled_spirit(
                "receive-link-spirit",
                SpiritMood::Idle,
                Tone::Lavender,
                0.58,
                cx.reduce_motion(),
            ))
    }

    pub(super) fn receive_link_input_row(&self, cx: &Context<Self>) -> Div {
        let locale = language(cx);
        row()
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
        let Some(receive_session) = model.receive_session.as_ref() else {
            return self.native_link_entry(theme, model, false, cx);
        };
        match receive_session.state {
            ReceiveSessionState::NeedsKey => self.native_link_entry(theme, model, true, cx),
            ReceiveSessionState::Connecting => self.native_connecting_view(theme, layout, cx),
            ReceiveSessionState::Failed => {
                Self::native_session_terminal_view(theme, receive_session, false, cx)
            }
            ReceiveSessionState::Stopped if receive_session.entries.is_empty() => {
                Self::native_session_terminal_view(theme, receive_session, true, cx)
            }
            ReceiveSessionState::Connected
            | ReceiveSessionState::Reconnecting
            | ReceiveSessionState::Stopped => receive_session.single_file.as_ref().map_or_else(
                || self.native_explorer_view(theme, model, receive_session, cx),
                |single| {
                    let inline = self.find_inline_single_file_transfer(model);
                    self.native_single_file_view(theme, model, receive_session, single, inline, cx)
                },
            ),
        }
    }

    fn find_inline_single_file_transfer<'a>(
        &self,
        model: &'a Model,
    ) -> Option<&'a ReceiveTransfer> {
        let op_id = self.receive_ui.inline_transfer_op.as_deref()?;
        model
            .receives
            .iter()
            .find(|transfer| transfer.operation_id == op_id)
    }

    fn native_link_entry(
        &self,
        theme: Theme,
        model: &Model,
        needs_key: bool,
        cx: &Context<Self>,
    ) -> Div {
        let locale = language(cx);
        let error_text = model
            .receive_open_error
            .as_ref()
            .map(|failure| locale.receive_open_error(failure));
        let disabled = model.receive_open_pending || self.runtime.selection_disabled(cx);

        column()
            .gap(px(24.))
            .w_full()
            .max_w(px(700.))
            .mx_auto()
            .child(Self::receive_link_hero(theme, cx))
            .child(
                column()
                    .gap(px(14.))
                    .child(
                        theme
                            .label(locale.text(Text::ShareLink), 16.)
                            .font_weight(FontWeight::SEMIBOLD),
                    )
                    .child(self.receive_link_input_row(cx))
                    .when(needs_key, |col| {
                        col.child(
                            column()
                                .gap(px(8.))
                                .pt(px(4.))
                                .child(
                                    theme
                                        .label(locale.text(Text::DecryptionKey), 15.)
                                        .font_weight(FontWeight::SEMIBOLD),
                                )
                                .child(self.receive_ui.key_input.clone())
                                .child(theme.caption(locale.text(Text::DecryptionKeyPrompt))),
                        )
                    })
                    .when_some(error_text, |col, message| {
                        col.child(
                            theme
                                .label(message, 14.)
                                .line_height(px(22.))
                                .text_color(Tone::Rose.text(theme)),
                        )
                    })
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
            )
    }

    fn native_connecting_view(&self, theme: Theme, layout: FlowLayout, cx: &Context<Self>) -> Div {
        let locale = language(cx);
        column()
            .items_center()
            .gap(px(20.))
            .child(scaled_spirit(
                "receive-connecting-spirit",
                SpiritMood::Receiving,
                Tone::Lavender,
                layout.scene_scale(),
                cx.reduce_motion(),
            ))
            .child(theme.heading(locale.text(Text::OpeningShare), 26.))
            .child(
                theme
                    .label(locale.text(Text::ConnectingSecurely), 16.)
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
        theme: Theme,
        session: &ReceiveSession,
        stopped: bool,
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

        column()
            .items_center()
            .gap(px(16.))
            .py(px(16.))
            .child(theme.icon_tile(Icon::Alert, tone, 56.))
            .child(theme.heading(locale.text(title), 24.))
            .when(!detail.is_empty(), |col| {
                col.child(
                    theme
                        .label(detail, 15.)
                        .text_color(theme.muted_text())
                        .text_center()
                        .max_w(px(520.)),
                )
            })
            .child(
                row()
                    .gap(px(12.))
                    .pt(px(6.))
                    .when(!stopped, |el| {
                        el.child(Self::button(
                            "retry-open-link",
                            locale.text(Text::Retry),
                            Icon::Refresh,
                            ButtonStyle::Primary,
                            Action::OpenPreview,
                            cx,
                        ))
                    })
                    .child(Self::button(
                        "terminal-another-link",
                        locale.text(Text::AnotherLink),
                        Icon::Link,
                        ButtonStyle::Secondary,
                        Action::ResetReceive,
                        cx,
                    )),
            )
    }

    pub fn open_native_receive_link(&self, window: &mut Window, cx: &mut Context<Self>) {
        let url = self.link_input.read(cx).value().trim().to_owned();
        let key_value = self.receive_ui.key_input.read(cx).value().trim().to_owned();
        let separate_key = (!key_value.is_empty()).then_some(key_value);
        let connectivity = cx.global::<ReceiveConnectivitySettings>().choice.to_host();
        let Runtime::Native(session) = &self.runtime else {
            return;
        };
        let host = session.host.clone();
        host.update(cx, |store, cx| {
            store.receive_open(
                ReceiveOpenInput {
                    url,
                    separate_key,
                    connectivity,
                },
                cx,
            );
        });
        self.focus_task(window, cx);
    }

    pub fn reset_native_receive(&mut self, window: &mut Window, cx: &mut Context<Self>) {
        if let Runtime::Native(session) = &self.runtime {
            let host = session.host.clone();
            host.update(cx, |store, cx| {
                store.receive_close_session(cx);
            });
        }
        self.receive_ui.sync_session(None);
        self.link_input
            .update(cx, |input, cx| input.set_value("", cx));
        self.receive_ui
            .key_input
            .update(cx, |input, cx| input.set_value("", cx));
        let focus = self.link_input.read(cx).focus_handle(cx);
        window.focus(&focus, cx);
    }

    pub fn clear_native_receive_open_error(&self, cx: &mut Context<Self>) {
        if let Runtime::Native(session) = &self.runtime
            && session.model(cx).receive_open_error.is_some()
        {
            let host = session.host.clone();
            host.update(cx, crate::live::HostStore::clear_receive_open_error);
        }
    }

    pub fn sync_native_receive_state(
        &mut self,
        previous: &Model,
        current: &Model,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        let prev_state = previous.receive_session.as_ref().map(|s| s.state);
        let curr_session = current.receive_session.as_ref();
        self.receive_ui
            .sync_session(curr_session.map(|s| s.session_id.as_str()));

        // Focus the separate decryption key field automatically when the host asks for it.
        if self.page == Page::Receive
            && curr_session.is_some_and(|s| s.state == ReceiveSessionState::NeedsKey)
            && prev_state != Some(ReceiveSessionState::NeedsKey)
        {
            let key_focus = self.receive_ui.key_input.read(cx).focus_handle(cx);
            window.focus(&key_focus, cx);
        }
    }

    pub(super) fn browse_native_directory(
        &self,
        session_id: String,
        directory_id: String,
        name: String,
        cx: &mut Context<Self>,
    ) {
        if let Runtime::Native(session) = &self.runtime {
            let host = session.host.clone();
            host.update(cx, |store, cx| {
                store.receive_browse(
                    ReceiveBrowseInput {
                        session_id,
                        directory_id: Some(directory_id),
                        name: Some(name),
                        ..Default::default()
                    },
                    cx,
                );
            });
        }
    }

    pub(super) fn browse_native_breadcrumb(
        &self,
        session_id: String,
        breadcrumb_index: usize,
        cx: &mut Context<Self>,
    ) {
        if let Runtime::Native(session) = &self.runtime {
            let host = session.host.clone();
            host.update(cx, |store, cx| {
                store.receive_browse(
                    ReceiveBrowseInput {
                        session_id,
                        breadcrumb_index: Some(breadcrumb_index),
                        ..Default::default()
                    },
                    cx,
                );
            });
        }
    }

    pub(super) fn browse_native_page(
        &self,
        session_id: String,
        page_index: u32,
        force_refresh: bool,
        cx: &mut Context<Self>,
    ) {
        if let Runtime::Native(session) = &self.runtime {
            let host = session.host.clone();
            host.update(cx, |store, cx| {
                store.receive_browse(
                    ReceiveBrowseInput {
                        session_id,
                        page_index,
                        force_refresh,
                        ..Default::default()
                    },
                    cx,
                );
            });
        }
    }

    pub(super) fn download_explorer_selection(
        &mut self,
        session_id: String,
        cx: &mut Context<Self>,
    ) {
        let paths = self.receive_ui.selected_paths();
        let selected_kind = self.receive_ui.selection_kind();
        let single_path = (paths.len() == 1).then(|| paths[0].clone());
        let (selection, display_name, display_kind) = if paths.is_empty() {
            (ReceiveSelection::All, None, None)
        } else if paths.len() == 1 {
            let name = paths[0].rsplit('/').next().map(str::to_owned);
            (
                ReceiveSelection::Paths(paths),
                name,
                selected_kind.or(Some(ReceiveTransferKind::File)),
            )
        } else {
            let count = paths.len();
            let first = paths[0].rsplit('/').next().unwrap_or("Files");
            let label = format!("{first} (+{})", count - 1);
            (
                ReceiveSelection::Paths(paths),
                Some(label),
                Some(ReceiveTransferKind::Selection),
            )
        };
        self.receive_ui.clear_selection();
        let op_id = self.start_native_receive_download(
            session_id,
            selection,
            display_name,
            display_kind,
            false,
            cx,
        );
        if let (Some(path), Some(op_id)) = (single_path, op_id) {
            self.receive_ui.record_entry_transfer(path, op_id);
        }
    }

    pub(super) fn start_entry_quick_download(
        &mut self,
        session_id: String,
        canonical_path: String,
        display_name: String,
        kind: ReceiveTransferKind,
        cx: &mut Context<Self>,
    ) {
        let op_id = self.start_native_receive_download(
            session_id,
            ReceiveSelection::Paths(vec![canonical_path.clone()]),
            Some(display_name),
            Some(kind),
            false,
            cx,
        );
        if let Some(op_id) = op_id {
            self.receive_ui.record_entry_transfer(canonical_path, op_id);
        }
    }

    pub(super) fn resume_retained_from_stage(
        &mut self,
        operation_id: &str,
        inline: bool,
        cx: &mut Context<Self>,
    ) {
        self.resume_native_receive(operation_id, cx);
        if inline {
            self.receive_ui.inline_transfer_op = Some(operation_id.to_owned());
        } else {
            self.notify_with_action(
                Text::DownloadStartedToast,
                Some((
                    Text::ViewTransfers,
                    Icon::Activity,
                    Action::Navigate(Page::Transfers),
                )),
                cx,
            );
        }
        cx.notify();
    }

    pub(super) fn start_native_receive_download(
        &mut self,
        session_id: String,
        selection: ReceiveSelection,
        display_name: Option<String>,
        display_kind: Option<ReceiveTransferKind>,
        inline: bool,
        cx: &mut Context<Self>,
    ) -> Option<String> {
        let destination = cx.global::<DownloadDirectorySettings>().display_path();
        let connectivity = cx.global::<ReceiveConnectivitySettings>().choice.to_host();
        let Runtime::Native(session) = &self.runtime else {
            return None;
        };
        let host = session.host.clone();
        let op_id = host.update(cx, |store, cx| {
            store.receive_download(
                ReceiveDownloadInput {
                    session_id,
                    destination,
                    selection,
                    display_name,
                    display_kind,
                    connectivity: Some(connectivity),
                },
                cx,
            )
        });
        if let Some(ref op_id) = op_id {
            if inline {
                self.receive_ui.inline_transfer_op = Some(op_id.clone());
            } else {
                self.notify_with_action(
                    Text::DownloadStartedToast,
                    Some((
                        Text::ViewTransfers,
                        Icon::Activity,
                        Action::Navigate(Page::Transfers),
                    )),
                    cx,
                );
            }
            cx.notify();
        }
        op_id
    }

    pub fn pause_native_receive(&self, operation_id: &str, cx: &mut Context<Self>) {
        if let Runtime::Native(session) = &self.runtime {
            let host = session.host.clone();
            host.update(cx, |store, cx| store.receive_pause(operation_id, cx));
        }
    }

    pub fn resume_native_receive(&self, operation_id: &str, cx: &mut Context<Self>) {
        if let Runtime::Native(session) = &self.runtime {
            let host = session.host.clone();
            host.update(cx, |store, cx| store.receive_resume(operation_id, cx));
        }
    }

    pub fn redownload_native_receive(&self, operation_id: &str, cx: &mut Context<Self>) {
        if let Runtime::Native(session) = &self.runtime {
            let host = session.host.clone();
            host.update(cx, |store, cx| store.receive_redownload(operation_id, cx));
        }
    }

    pub fn confirm_discard_native_receive(
        &self,
        operation_id: &str,
        has_saved_data: bool,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        if !has_saved_data {
            self.discard_native_receive(operation_id, cx);
            return;
        }
        let locale = language(cx);
        let op_id = operation_id.to_owned();
        let answer = window.prompt(
            PromptLevel::Warning,
            locale.text(Text::DiscardConfirmTitle),
            Some(locale.text(Text::DiscardConfirmDetail)),
            &[
                PromptButton::Cancel(locale.text(Text::Cancel).into()),
                PromptButton::Other(locale.text(Text::DiscardConfirmAction).into()),
            ],
            cx,
        );
        cx.spawn_in(window, async move |view, cx| {
            if answer.await == Ok(1) {
                let _ = view.update(cx, |this, cx| {
                    this.discard_native_receive(&op_id, cx);
                });
            }
        })
        .detach();
    }

    pub fn discard_native_receive(&self, operation_id: &str, cx: &mut Context<Self>) {
        if let Runtime::Native(session) = &self.runtime {
            let host = session.host.clone();
            host.update(cx, |store, cx| store.receive_discard(operation_id, cx));
        }
    }

    pub fn dismiss_native_receive(&self, operation_id: &str, cx: &mut Context<Self>) {
        if let Runtime::Native(session) = &self.runtime {
            let host = session.host.clone();
            host.update(cx, |store, cx| store.receive_dismiss(operation_id, cx));
        }
    }

    pub fn reveal_received_path(&mut self, target: &str, cx: &mut Context<Self>) {
        let path = Path::new(target);
        if path.is_file() {
            cx.reveal_path(path);
        } else if path.is_dir() {
            cx.open_with_system(path);
        } else if let Some(parent) = path.parent().filter(|dir| dir.is_dir()) {
            cx.open_with_system(parent);
        } else {
            self.notify(Text::SavedFolderUnavailable, cx);
        }
    }
}
