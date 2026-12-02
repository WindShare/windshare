use crate::localization::{LanguageSettings, Text, language};
use crate::{
    flow_state::{CopyFeedback, LinkFeedback, ReceiveFlow, ShareFlow},
    layout::{FlowLayout, MAX_PAGE_WIDTH, page_gutter},
    live::Runtime,
    model::{
        Action, Filter, Overlay, Page, SettingsSection, Share, Transfer, demo_shares,
        demo_transfers,
    },
    motion::lerp,
    overlays::OverlayFrame,
    sharing::{IntroAnchors, LinkDisclosure},
};
use gpui::{
    Animation, AnimationExt, App, AppContext, ElementId, Entity, FocusHandle, Focusable,
    KeyDownEvent, SharedString, Stateful, Subscription, Window, ease_out_quint, prelude::*, px,
};
use std::time::Duration;
use windshare_ui::InputEvent;
use windshare_ui::{
    Button, ButtonStyle, COMPACT_WIDTH, Icon, Input, Theme, Tone, UI_FONT, advance_focus, column,
    icon, row,
};

pub struct Desktop {
    pub page: Page,
    pub settings_section: SettingsSection,
    pub super_share: Entity<crate::supershare::SuperShare>,
    pub filter: Filter,
    pub shares: Vec<Share>,
    pub transfers: Vec<Transfer>,
    pub grid: bool,
    pub search: Entity<Input>,
    pub link_input: Entity<Input>,
    pub share_flow: ShareFlow,
    pub runtime: Runtime,
    pub network_ui: crate::network::NetworkSettingsState,
    pub community_notice: crate::network::CommunityNoticeState,
    pub account_ui: crate::account::AccountSettingsState,
    pub share_reveal_wakeup: Option<gpui::Task<()>>,
    pub intro_anchors: IntroAnchors,
    pub receive_flow: ReceiveFlow,
    pub copy_feedback: CopyFeedback,
    pub primary_focus: FocusHandle,
    pub operation_sequence: usize,
    pub overlays: Vec<OverlayFrame>,
    pub link_disclosure: LinkDisclosure,
    pub toast: Option<(usize, Text)>,
    pub preview_transfer_details: bool,
    pub browser_trace: bool,
    pub dialog_sequence: usize,
    toast_sequence: usize,
    pub focus: FocusHandle,
    _subscriptions: Vec<Subscription>,
}
impl Desktop {
    pub fn new(window: &mut Window, runtime: Runtime, cx: &mut Context<Self>) -> Self {
        let preview = runtime.is_preview();
        let locale = language(cx);
        let search = cx.new(|cx| {
            Input::new(locale.text(Text::SearchShares), cx)
                .placeholder(locale.text(Text::SearchShares))
        });
        let link_input =
            cx.new(|cx| Input::new(locale.text(Text::ShareLink), cx).accent(Tone::Lavender));
        let redeem_mode = match &runtime {
            Runtime::Preview(_) => crate::supershare::RedeemMode::Preview,
            Runtime::Native(session) => crate::supershare::RedeemMode::Native(session.host.clone()),
        };
        let super_share = cx.new(|cx| crate::supershare::SuperShare::new(window, redeem_mode, cx));
        let mut subscriptions = vec![
            cx.observe(&super_share, |_, _, cx| cx.notify()),
            cx.subscribe_in(&super_share, window, |this, _, _, window, cx| {
                this.navigate(Page::Share, window, cx);
                cx.notify();
            }),
            cx.observe_global_in::<LanguageSettings>(window, |this, window, cx| {
                let locale = language(cx);
                window.set_window_title(locale.text(Text::WindowTitle));
                this.search.update(cx, |input, cx| {
                    input.set_labels(
                        locale.text(Text::SearchShares),
                        locale.text(Text::SearchShares),
                        cx,
                    );
                });
                this.link_input.update(cx, |input, cx| {
                    input.set_labels(locale.text(Text::ShareLink), "", cx);
                });
                cx.notify();
            }),
            cx.subscribe(&search, |this, _, _, cx| {
                if this.page == Page::Shares {
                    cx.notify();
                }
            }),
            cx.subscribe_in(&link_input, window, |this, _, event, window, cx| {
                if matches!(event, InputEvent::Submit) {
                    this.dispatch(Action::OpenPreview, window, cx);
                } else if matches!(
                    this.receive_flow,
                    ReceiveFlow::Link {
                        feedback: LinkFeedback::Invalid
                    }
                ) {
                    this.receive_flow = ReceiveFlow::default();
                    cx.notify();
                }
            }),
        ];
        subscriptions.extend(windshare_ui::observe_theme(window, cx));
        let focus = cx.focus_handle();
        let primary_focus = cx.focus_handle();
        window.focus(&primary_focus, cx);
        if let Runtime::Native(session) = &runtime {
            subscriptions.push(Self::observe_runtime(&session.host, window, cx));
            Self::observe_activations(session.application.clone(), window, cx);
            let view = cx.entity().downgrade();
            // Visibility can change while the window is no longer drawing frames.
            subscriptions.push(window.observe_window_visibility(move |_, window, cx| {
                let _ = view.update(cx, |this, cx| this.sync_account_view_visibility(window, cx));
            }));
        }
        Self {
            page: Page::Share,
            settings_section: SettingsSection::General,
            super_share,
            filter: Filter::All,
            shares: if preview { demo_shares() } else { Vec::new() },
            transfers: if preview {
                demo_transfers()
            } else {
                Vec::new()
            },
            grid: true,
            search,
            link_input,
            share_flow: ShareFlow::Choose,
            community_notice: Self::initial_community_notice(&runtime, cx),
            runtime,
            network_ui: crate::network::NetworkSettingsState::default(),
            account_ui: crate::account::AccountSettingsState::default(),
            share_reveal_wakeup: None,
            intro_anchors: IntroAnchors::default(),
            receive_flow: ReceiveFlow::default(),
            copy_feedback: CopyFeedback::Idle,
            primary_focus,
            operation_sequence: if preview { 3 } else { 0 },
            overlays: Vec::new(),
            link_disclosure: LinkDisclosure::default(),
            toast: None,
            preview_transfer_details: true,
            browser_trace: false,
            dialog_sequence: 0,
            toast_sequence: 0,
            focus,
            _subscriptions: subscriptions,
        }
    }
    pub fn button(
        id: impl Into<ElementId>,
        text: impl Into<gpui::SharedString>,
        symbol: Icon,
        style: ButtonStyle,
        action: Action,
        cx: &Context<Self>,
    ) -> Button {
        Button::new(id, text)
            .icon(symbol)
            .style(style)
            .on_press(cx.listener(move |this, (), window, cx| this.dispatch(action, window, cx)))
    }
    pub fn setting_switch(
        theme: Theme,
        id: impl Into<ElementId>,
        label: impl Into<SharedString>,
        checked: bool,
        action: Option<Action>,
        cx: &Context<Self>,
    ) -> Stateful<gpui::Div> {
        theme
            .toggle(id, checked, action.is_some())
            .aria_label(label)
            .when_some(action, |control, action| {
                control.on_click(cx.listener(move |this, _, window, cx| {
                    cx.stop_propagation();
                    this.dispatch(action, window, cx);
                }))
            })
    }

    pub fn notify(&mut self, message: Text, cx: &mut Context<Self>) {
        if !cx
            .global::<crate::preferences::NotificationsSettings>()
            .choice
            .enabled()
        {
            return;
        }
        self.toast_sequence += 1;
        let id = self.toast_sequence;
        self.toast = Some((id, message));
        cx.spawn(async move |view, cx| {
            cx.background_executor().timer(Duration::from_secs(4)).await;
            let _ = view.update(cx, |this, cx| {
                if this
                    .toast
                    .as_ref()
                    .is_some_and(|(current, _)| *current == id)
                {
                    this.toast = None;
                    cx.notify();
                }
            });
        })
        .detach();
        cx.notify();
    }
    pub fn open_overlay(&mut self, overlay: Overlay, window: &mut Window, cx: &mut Context<Self>) {
        let scope = cx.focus_handle();
        let initial_focus = scope.clone();
        self.open_scoped_overlay(overlay, scope, &initial_focus, None, window, cx);
    }

    pub fn open_scoped_overlay(
        &mut self,
        overlay: Overlay,
        scope: FocusHandle,
        initial_focus: &FocusHandle,
        subscription: Option<Subscription>,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        self.dialog_sequence += 1;
        // Capture the caller's focus before moving focus into the new dialog so
        // closing restores an existing control rather than the unmounted overlay.
        let return_focus = window.focused(cx);
        window.focus(initial_focus, cx);
        tracing::info!(
            event = "desktop.overlay_opened",
            session = std::process::id(),
            overlay = ?overlay,
            has_return_focus = return_focus.is_some(),
            depth = self.overlays.len() + 1,
        );
        self.overlays.push(OverlayFrame {
            content: overlay,
            return_focus,
            scope,
            sequence: self.dialog_sequence,
            _subscription: subscription,
        });
    }

    pub fn replace_top_overlay(
        &mut self,
        overlay: Overlay,
        scope: FocusHandle,
        initial_focus: &FocusHandle,
        subscription: Option<Subscription>,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        let Some(previous) = self.overlays.pop() else {
            self.open_scoped_overlay(overlay, scope, initial_focus, subscription, window, cx);
            return;
        };
        self.dialog_sequence += 1;
        // Preserve the replaced overlay's return_focus so dismissing the new dialog
        // returns to the caller beneath rather than the dropped modal.
        window.focus(initial_focus, cx);
        tracing::info!(
            event = "desktop.overlay_replaced",
            session = std::process::id(),
            previous = ?previous.content,
            overlay = ?overlay,
            has_return_focus = previous.return_focus.is_some(),
            depth = self.overlays.len() + 1,
        );
        self.overlays.push(OverlayFrame {
            content: overlay,
            return_focus: previous.return_focus,
            scope,
            sequence: self.dialog_sequence,
            _subscription: subscription,
        });
        self.observe_account_overlay_dismissed(cx);
    }

    pub fn close_overlay(&mut self, window: &mut Window, cx: &mut Context<Self>) {
        let Some(frame) = self.overlays.pop() else {
            return;
        };
        if matches!(frame.content, Overlay::SharingSetup(..)) && self.overlays.is_empty() {
            self.observe_active_network_setup(cx);
        }
        self.observe_account_overlay_dismissed(cx);
        let fallback = self
            .overlays
            .last()
            .map_or(&self.focus, |frame| &frame.scope);
        window.focus(frame.return_focus.as_ref().unwrap_or(fallback), cx);
        tracing::info!(
            event = "desktop.overlay_closed",
            session = std::process::id(),
            overlay = ?frame.content,
            restored_focus = frame.return_focus.is_some(),
            remaining = self.overlays.len(),
        );
    }
    pub fn navigate(&mut self, page: Page, window: &mut Window, cx: &mut Context<Self>) {
        if !self.page_available(page) {
            return;
        }
        if page == Page::SuperShare {
            self.super_share
                .update(cx, crate::supershare::SuperShare::enter);
        } else if self.page == Page::SuperShare {
            self.super_share
                .update(cx, crate::supershare::SuperShare::leave);
        }
        if page == Page::Settings {
            if !self.settings_section_available(self.settings_section, cx) {
                self.settings_section = SettingsSection::General;
            }
            self.refresh_settings_section(cx);
        }
        self.page = page;
        self.overlays.clear();
        self.network_ui.clear_transient();
        self.sync_account_settings_route(cx);
        self.observe_active_network_setup(cx);
        self.link_disclosure = LinkDisclosure::Summary;
        self.focus_task(window, cx);
    }

    pub fn settings_section_available(&self, section: SettingsSection, cx: &App) -> bool {
        match section {
            SettingsSection::General | SettingsSection::Network | SettingsSection::Diagnostics => {
                true
            }
            SettingsSection::Account => self.account_view(cx).is_some(),
        }
    }

    pub fn select_settings_section(
        &mut self,
        section: SettingsSection,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        let next = if self.settings_section_available(section, cx) {
            section
        } else {
            SettingsSection::General
        };
        tracing::info!(
            event = "desktop.settings_section_changed",
            session = std::process::id(),
            from = ?self.settings_section,
            to = ?next,
        );
        self.settings_section = next;
        self.network_ui.clear_transient();
        if self.page == Page::Settings {
            self.overlays.clear();
            self.refresh_settings_section(cx);
            self.observe_active_network_setup(cx);
            self.sync_account_settings_route(cx);
        } else {
            self.navigate(Page::Settings, window, cx);
        }
    }

    fn refresh_settings_section(&self, cx: &App) {
        let Runtime::Native(session) = &self.runtime else {
            return;
        };
        session.controller(cx).refresh_preferences();
        if self.settings_section == SettingsSection::Account {
            session.controller(cx).reload_account_selection();
        }
    }
    pub fn focus_task(&self, window: &mut Window, cx: &mut App) {
        let focus = match self.page {
            Page::Receive if matches!(self.receive_flow, ReceiveFlow::Link { .. }) => {
                self.link_input.read(cx).focus_handle(cx)
            }
            Page::Share | Page::Receive => self.primary_focus.clone(),
            Page::SuperShare => self.super_share.read(cx).focus_handle(cx),
            _ => self.focus.clone(),
        };
        window.focus(&focus, cx);
    }
    fn handle_key(&mut self, event: &KeyDownEvent, window: &mut Window, cx: &mut Context<Self>) {
        let key = &event.keystroke;
        if key.key == "tab" {
            let scope = self
                .overlays
                .last()
                .map_or(&self.focus, |frame| &frame.scope);
            advance_focus(scope, key.modifiers.shift, window, cx);
            cx.stop_propagation();
        } else if key.key == "escape" && !self.overlays.is_empty() {
            self.close_overlay(window, cx);
            cx.notify();
        } else if key.modifiers.control && key.key == "n" {
            self.dispatch(Action::NewShare, window, cx);
        } else if key.modifiers.control && key.key == "k" && self.overlays.is_empty() {
            self.navigate(Page::Shares, window, cx);
            let focus = self.search.read(cx).focus_handle(cx);
            window.focus(&focus, cx);
            cx.notify();
        }
    }
    fn page_content(&self, layout: FlowLayout, window: &Window, cx: &Context<Self>) -> gpui::Div {
        let theme = Theme::current(window, cx);
        let compact = window.viewport_size().width < px(COMPACT_WIDTH);
        match self.page {
            Page::Share => column().child(self.sharing_page(layout, window, cx)),
            Page::Receive => self.receiving_page(theme, layout, cx),
            Page::Shares => self.shares_page(theme, compact, cx),
            Page::Transfers => self.transfers_page(theme, cx),
            Page::Settings => column(),
            Page::Components => Self::components_page(theme, cx),
            Page::SuperShare => column().child(self.super_share.clone()),
        }
    }

    fn main_pane(&self, window: &Window, cx: &Context<Self>) -> gpui::Div {
        let theme = Theme::current(window, cx);
        // A showcase owns its layout; workspace gutters must not crop its visual canvas.
        let body = match self.page {
            Page::SuperShare => column().flex_1().min_h_0().child(self.super_share.clone()),
            Page::Settings => self.settings_workspace_page(window, cx),
            _ => self.workspace_page(window, cx),
        };
        column()
            .flex_1()
            .min_w_0()
            .child(Self::titlebar(window, cx))
            .child(body)
            .child(self.statusbar(theme, cx))
    }

    fn settings_workspace_page(&self, window: &Window, cx: &Context<Self>) -> gpui::Div {
        let locale = language(cx);
        let theme = Theme::current(window, cx);
        let compact = window.viewport_size().width < px(COMPACT_WIDTH);
        let gutter = px(page_gutter(compact));
        let active = self.active_settings_section(cx);
        column()
            .flex_1()
            .min_h_0()
            // Anchor the title and section switcher above the scroll region so
            // long preference sections never strand the user off-screen.
            .child(
                column()
                    .items_center()
                    .flex_shrink_0()
                    .px(gutter)
                    .pt(px(if compact { 16. } else { 22. }))
                    .pb(px(16.))
                    .child(
                        row()
                            .w_full()
                            .max_w(px(MAX_PAGE_WIDTH))
                            .flex_wrap()
                            .justify_between()
                            .gap(px(16.))
                            .child(theme.heading(
                                Page::Settings.title(locale),
                                if compact { 26. } else { 30. },
                            ))
                            .child(self.settings_tabs(theme, active, cx)),
                    ),
            )
            .child(
                column()
                    .id(("settings-scroll", active as usize))
                    .overflow_y_scroll()
                    .items_center()
                    .flex_1()
                    .min_h_0()
                    .px(gutter)
                    .pt(px(4.))
                    .pb(px(28.))
                    .child(
                        column()
                            .w_full()
                            .max_w(px(MAX_PAGE_WIDTH))
                            .flex_shrink_0()
                            .gap(px(16.))
                            .when_some(self.runtime.setup_cancellation_error(cx), |el, error| {
                                el.child(self.setup_cancellation_notice(theme, &error, cx))
                            })
                            .when_some(self.community_paused_notice(theme, cx), |el, notice| {
                                el.child(notice)
                            })
                            .when_some(self.account_notice(theme, cx), |el, notice| {
                                el.child(notice)
                            })
                            .when_some(
                                self.runtime
                                    .notice(self.settings_rendered_config_failure(active, cx), cx),
                                |el, error| {
                                    el.child(theme.card().p(px(18.)).child(
                                        theme.label(error, 15.).text_color(Tone::Rose.text(theme)),
                                    ))
                                },
                            )
                            .child(self.settings_section_body(theme, active, compact, cx)),
                    ),
            )
    }

    fn workspace_page(&self, window: &Window, cx: &Context<Self>) -> gpui::Div {
        let theme = Theme::current(window, cx);
        let compact = window.viewport_size().width < px(COMPACT_WIDTH);
        let layout = FlowLayout::for_window(window);
        let content = self.page_content(layout, window, cx);
        // A share entrance owns its reveal. Fading the whole page as well hides
        // the spirit's windup when Explorer opens or restores the sharing page.
        let content =
            if self.page == Page::Share && matches!(self.share_flow, ShareFlow::Running(_)) {
                content.into_any_element()
            } else {
                content
                    .with_animation(
                        ("page-enter", self.page as usize),
                        Animation::new(Duration::from_millis(if cx.reduce_motion() {
                            1
                        } else {
                            260
                        }))
                        .with_easing(ease_out_quint()),
                        gpui::Styled::opacity,
                    )
                    .into_any_element()
            };
        column().flex_1().min_h_0().child(
            column()
                .id(("page-scroll", self.page as usize))
                .overflow_y_scroll()
                .items_center()
                .flex_1()
                .min_h_0()
                .px(px(page_gutter(compact)))
                .pt(px(layout.page_top()))
                .pb(px(32.))
                .child(
                    column()
                        .w_full()
                        .max_w(px(MAX_PAGE_WIDTH))
                        .gap(px(24.))
                        // Share scenes own their headings and occupy the workspace.
                        // A persistent page introduction competes with the result.
                        .when(self.page == Page::Share, |el| el.flex_1().justify_center())
                        .when(self.page != Page::Share, |el| {
                            el.child(self.page_heading(theme, compact, cx))
                        })
                        .when_some(self.runtime.setup_cancellation_error(cx), |el, error| {
                            el.child(self.setup_cancellation_notice(theme, &error, cx))
                        })
                        .when_some(self.community_paused_notice(theme, cx), |el, notice| {
                            el.child(notice)
                        })
                        .when_some(self.account_notice(theme, cx), |el, notice| {
                            el.child(notice)
                        })
                        .when_some(
                            self.runtime
                                .notice(self.workspace_rendered_config_failure(cx), cx),
                            |el, error| {
                                el.child(theme.card().p(px(18.)).child(
                                    theme.label(error, 15.).text_color(Tone::Rose.text(theme)),
                                ))
                            },
                        )
                        .child(content),
                ),
        )
    }

    fn settings_rendered_config_failure<'a>(
        &'a self,
        active: SettingsSection,
        cx: &'a App,
    ) -> Option<&'a windshare_host::ConfigFailure> {
        if active == SettingsSection::Account {
            return self
                .account_view(cx)
                .filter(|view| view.status.state == windshare_host::AccountState::StorageError)
                .and_then(|view| view.config_failure.as_deref());
        }
        self.account_notice_config_failure(cx)
    }

    fn workspace_rendered_config_failure<'a>(
        &'a self,
        cx: &'a App,
    ) -> Option<&'a windshare_host::ConfigFailure> {
        if let Some(config) = self.share_card_rendered_config_failure(cx) {
            return Some(config);
        }
        self.account_notice_config_failure(cx)
    }

    fn share_card_rendered_config_failure<'a>(
        &'a self,
        cx: &'a App,
    ) -> Option<&'a windshare_host::ConfigFailure> {
        if self.page != Page::Share {
            return None;
        }
        let ShareFlow::Running(run) = self.share_flow else {
            return None;
        };
        let share = self.shares.iter().find(|share| share.id == run.share_id)?;
        if let crate::model::ShareSource::Native { operation_id } = &share.source
            && self.has_setup_return(operation_id, cx)
        {
            return None;
        }
        match &share.state {
            crate::model::ShareState::AwaitingConfiguration {
                blocking,
                error: Some(crate::model::ShareError::Config(config)),
            } if blocking.recovery == windshare_host::RecoveryAction::RepairSettings => {
                Some(config)
            }
            crate::model::ShareState::AwaitingAuthorization(
                windshare_host::ShareAuthorization::Official,
            ) => self
                .account_view(cx)
                .filter(|view| view.status.state == windshare_host::AccountState::StorageError)
                .and_then(|view| view.config_failure.as_deref()),
            _ => None,
        }
    }
}
impl Render for Desktop {
    fn render(&mut self, window: &mut Window, cx: &mut Context<Self>) -> impl IntoElement {
        self.sync_account_view_visibility(window, cx);
        self.intro_anchors.begin_frame();
        let locale = language(cx);
        let theme = Theme::current(window, cx);
        let compact = window.viewport_size().width < px(COMPACT_WIDTH);
        let pane = self.main_pane(window, cx);
        column()
            .size_full()
            .relative()
            .bg(theme.canvas())
            .font_family(UI_FONT)
            .text_color(theme.text())
            .text_size(px(16.))
            .track_focus(&self.focus)
            .tab_group()
            .on_key_down(cx.listener(Self::handle_key))
            .on_drop(
                cx.listener(|this, paths: &gpui::ExternalPaths, window, cx| {
                    cx.stop_propagation();
                    this.submit_native_share(
                        paths.paths().to_vec(),
                        windshare_activation::EntrySource::Drop,
                        window,
                        cx,
                    );
                }),
            )
            .when(self.page == Page::SuperShare, |root| {
                root.child(crate::supershare::backdrop(theme))
            })
            .child(
                row()
                    .items_stretch()
                    .flex_1()
                    .min_h_0()
                    .child(self.sidebar(theme, compact, cx))
                    .child(pane),
            )
            .when(!self.overlays.is_empty(), |root| {
                root.child(self.overlay_view(window, cx))
            })
            .when_some(self.toast, |root, (id, text)| {
                root.child(
                    row()
                        .absolute()
                        .bottom(px(52.))
                        .right(px(32.))
                        .gap(px(12.))
                        .px(px(22.))
                        .py(px(16.))
                        .rounded(px(16.))
                        .bg(theme.notification_surface())
                        .border_1()
                        .border_color(theme.notification_border())
                        .shadow_sm()
                        .child(icon(Icon::Check, 18.).text_color(theme.accent_text()))
                        .child(
                            theme
                                .label(locale.text(text), 16.)
                                .text_color(theme.accent_text()),
                        )
                        .with_animation(
                            ("toast", id),
                            Animation::new(Duration::from_millis(if cx.reduce_motion() {
                                1
                            } else {
                                280
                            }))
                            .with_easing(ease_out_quint()),
                            |el, delta| el.opacity(delta).bottom(px(lerp(44., 52., delta))),
                        ),
                )
            })
    }
}
