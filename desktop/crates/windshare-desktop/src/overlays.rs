use crate::localization::{Text, language};
use crate::{
    desktop::Desktop,
    model::{Action, Overlay},
    motion::{SpiritMood, spirit_scene},
    receiving::{LONG_TITLE_TOOLTIP_COLUMNS, display_width_columns},
    sharing::{detail_width, enlarged_qr_side},
};
use gpui::{
    Animation, AnimationExt, AnyElement, Div, FocusHandle, MouseButton, Role, Subscription, Window,
    ease_out_quint, prelude::*, px,
};
use std::time::Duration;
use windshare_ui::{ButtonStyle, Icon, MOTION_MS, Theme, Tone, column, row, text_tooltip};

#[cfg(test)]
#[path = "overlays_tests.rs"]
mod tests;

pub const OVERLAY_MARGIN: f32 = 40.;
pub const OVERLAY_PADDING: f32 = 30.;
const DEFAULT_OVERLAY_WIDTH: f32 = 540.;

pub struct OverlayFrame {
    pub content: Overlay,
    pub return_focus: Option<FocusHandle>,
    pub scope: FocusHandle,
    pub sequence: usize,
    pub _subscription: Option<Subscription>,
}

impl Desktop {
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
        if matches!(frame.content, Overlay::ReceivePreview) {
            self.on_receive_preview_overlay_closed(window, cx);
        }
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

    pub(crate) fn has_receive_preview_overlay(&self) -> bool {
        self.overlays
            .iter()
            .any(|frame| matches!(frame.content, Overlay::ReceivePreview))
    }

    /// Removes every `Overlay::ReceivePreview` frame from the overlay stack,
    /// closing top-of-stack frames normally and splicing buried frames while
    /// preserving focus restoration for the dialogs above them.
    pub(crate) fn dismiss_receive_preview_overlay(
        &mut self,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) -> bool {
        let removed_buried = remove_non_top_matching(
            &mut self.overlays,
            |frame| matches!(frame.content, Overlay::ReceivePreview),
            |removed, upper| {
                upper.return_focus = removed.return_focus;
            },
        );
        if removed_buried > 0 {
            tracing::info!(
                event = "desktop.overlay_removed",
                session = std::process::id(),
                overlay = ?Overlay::ReceivePreview,
                removed = removed_buried,
                remaining = self.overlays.len(),
            );
        }
        let mut closed_top = false;
        while matches!(
            self.overlays.last().map(|frame| &frame.content),
            Some(Overlay::ReceivePreview)
        ) {
            self.close_overlay(window, cx);
            closed_top = true;
        }
        removed_buried > 0 || closed_top
    }

    pub fn overlay_view(&self, window: &Window, cx: &Context<Self>) -> impl IntoElement {
        // Keep lower layers mounted: their stable element state owns the focus handles
        // that an enlarged QR must return to. Each layer has its own keyboard scope.
        column()
            .id("overlay-stack")
            .absolute()
            .inset_0()
            .size_full()
            .children(
                self.overlays
                    .iter()
                    .map(|frame| self.overlay_frame(frame, window, cx)),
            )
    }

    fn overlay_frame(
        &self,
        frame: &OverlayFrame,
        window: &Window,
        cx: &Context<Self>,
    ) -> impl IntoElement {
        let locale = language(cx);
        let theme = Theme::current(window, cx);
        let (title, width, content): (gpui::SharedString, f32, AnyElement) = match &frame.content {
            Overlay::Detail(id) => {
                let share = self.shares.iter().find(|share| share.id == *id);
                (
                    locale.text(Text::ShareDetails).into(),
                    detail_width(share, window),
                    self.share_detail(theme, *id, window, cx).into_any_element(),
                )
            }
            Overlay::ShareQr(id) => {
                let share = self.shares.iter().find(|share| share.id == *id);
                let title = if share.is_some_and(|share| share.is_traced(self.browser_trace)) {
                    locale.text(Text::ScanDiagnosticQr)
                } else {
                    locale.text(Text::ScanToReceive)
                };
                (
                    title.into(),
                    share.map_or(DEFAULT_OVERLAY_WIDTH, |share| {
                        OVERLAY_PADDING
                            .mul_add(2., enlarged_qr_side(share, self.browser_trace, window))
                    }),
                    self.share_qr_detail(theme, *id, window, cx)
                        .into_any_element(),
                )
            }
            Overlay::SharingSetup(_, dialog) => (
                locale.text(dialog.read(cx).title()).into(),
                DEFAULT_OVERLAY_WIDTH,
                dialog.clone().into_any_element(),
            ),
            Overlay::Account(dialog) => (
                locale.text(dialog.read(cx).title(cx)).into(),
                DEFAULT_OVERLAY_WIDTH,
                dialog.clone().into_any_element(),
            ),
            Overlay::Help => (
                locale.text(Text::About).into(),
                DEFAULT_OVERLAY_WIDTH,
                self.about_dialog(theme, cx).into_any_element(),
            ),
            Overlay::ReceivePreview => (
                self.receive_preview_overlay_title(cx).into(),
                Self::receive_preview_overlay_width(window),
                self.receive_preview_lightbox(theme, window, cx)
                    .into_any_element(),
            ),
        };
        let is_preview_lightbox = matches!(frame.content, Overlay::ReceivePreview);
        let subtitle = if is_preview_lightbox {
            self.receive_preview_overlay_subtitle()
        } else {
            None
        };
        let modal = theme
            .card()
            .id(("dialog", frame.sequence))
            .role(Role::Dialog)
            .aria_label(title.clone())
            .w(px(width))
            .max_w(window.viewport_size().width - px(OVERLAY_MARGIN * 2.))
            .max_h(window.viewport_size().height - px(OVERLAY_MARGIN * 2.))
            .p(px(OVERLAY_PADDING))
            .gap(px(if is_preview_lightbox { 16. } else { 26. }))
            .when(
                !is_preview_lightbox,
                gpui::StatefulInteractiveElement::overflow_y_scroll,
            )
            .shadow_sm()
            .track_focus(&frame.scope)
            .tab_group()
            .on_mouse_down(MouseButton::Left, |_, _, cx| cx.stop_propagation())
            .child(
                row()
                    .justify_between()
                    .items_start()
                    .gap(px(20.))
                    .child(
                        column()
                            .flex_1()
                            .min_w_0()
                            .gap(px(4.))
                            .child({
                                let long_title =
                                    display_width_columns(&title) > LONG_TITLE_TOOLTIP_COLUMNS;
                                theme
                                    .heading(
                                        title.clone(),
                                        if is_preview_lightbox { 20. } else { 26. },
                                    )
                                    .id(("dialog-title", frame.sequence))
                                    .min_w_0()
                                    .truncate()
                                    .when(long_title, |node| node.tooltip(text_tooltip(title)))
                            })
                            .when_some(subtitle, |col, meta| col.child(theme.caption(meta))),
                    )
                    .child(
                        Self::button(
                            "dialog-close",
                            "",
                            Icon::Close,
                            ButtonStyle::Ghost,
                            Action::Close,
                            cx,
                        )
                        .tooltip(locale.text(Text::CloseDialog)),
                    ),
            )
            .child(content);
        row()
            .id(("overlay", frame.sequence))
            .absolute()
            .inset_0()
            .size_full()
            .items_center()
            .justify_center()
            .bg(theme.overlay())
            .occlude()
            .on_mouse_down(
                MouseButton::Left,
                cx.listener(|this, _, window, cx| this.dispatch(Action::Close, window, cx)),
            )
            .child(
                modal.with_animation(
                    ("dialog-enter", frame.sequence),
                    Animation::new(Duration::from_millis(if cx.reduce_motion() {
                        1
                    } else {
                        MOTION_MS
                    }))
                    .with_easing(ease_out_quint()),
                    gpui::Styled::opacity,
                ),
            )
    }

    fn about_dialog(&self, theme: Theme, cx: &Context<Self>) -> Div {
        let locale = language(cx);
        column()
            .gap(px(20.))
            .items_center()
            .child(spirit_scene(
                "about-spirit",
                SpiritMood::Happy,
                Tone::Mint,
                cx.reduce_motion(),
            ))
            .child(theme.heading(locale.text(Text::AboutTagline), 24.))
            .child(
                theme
                    .label(locale.text(Text::AboutDescription), 16.)
                    .text_color(theme.muted_text())
                    .line_height(px(28.))
                    .text_center(),
            )
            .when(self.runtime.is_preview(), |col| {
                col.child(theme.separator()).child(
                    theme
                        .caption(locale.text(Text::AboutPreview))
                        .text_center()
                        .line_height(px(24.)),
                )
            })
            .child(Self::button(
                "about-done",
                locale.text(Text::GotIt),
                Icon::Check,
                ButtonStyle::Primary,
                Action::Close,
                cx,
            ))
    }
}

fn remove_non_top_matching<T, P, F>(
    frames: &mut Vec<T>,
    mut matches_target: P,
    mut forward_return_focus: F,
) -> usize
where
    P: FnMut(&T) -> bool,
    F: FnMut(T, &mut T),
{
    let mut removed = 0;
    let mut index = 0;
    while index + 1 < frames.len() {
        if matches_target(&frames[index]) {
            let frame = frames.remove(index);
            forward_return_focus(frame, &mut frames[index]);
            removed += 1;
        } else {
            index += 1;
        }
    }
    removed
}
