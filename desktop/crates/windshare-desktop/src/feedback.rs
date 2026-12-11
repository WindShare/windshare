use crate::{
    desktop::Desktop,
    live::SubmissionError,
    localization::{Language, Text, language},
    model::Action,
};
use gpui::{
    Animation, AnimationExt, Context, Div, MouseButton, Role, ease_out_quint, prelude::*, px,
};
use std::time::Duration;
use windshare_ui::{Button, ButtonStyle, Icon, Theme, Tone, column, icon, row};

#[cfg(test)]
#[path = "feedback_tests.rs"]
mod tests;

const TOAST_DURATION_SECS: u64 = 4;
const ACTION_TOAST_DURATION_SECS: u64 = 5;
const FEEDBACK_BOTTOM_OFFSET: f32 = 52.;
const FEEDBACK_RIGHT_OFFSET: f32 = 32.;
const FEEDBACK_STACK_GAP: f32 = 10.;
const ERROR_ALERT_MAX_WIDTH: f32 = 460.;
const FEEDBACK_REVEAL_MS: u64 = 280;

#[derive(Clone, Copy, Debug)]
pub struct Toast {
    pub id: usize,
    pub message: Text,
    pub action: Option<(Text, Icon, Action)>,
}

/// Actionable error payload rendered in the active desktop language on every frame.
#[derive(Clone, Debug, PartialEq, Eq)]
pub enum ErrorMessage {
    #[cfg(any(target_os = "macos", test))]
    SelectionUrl(windshare_activation::SelectionUrlError),
    Submission(SubmissionError),
    Text(Text),
    Raw(String),
}

impl ErrorMessage {
    fn is_empty(&self) -> bool {
        match self {
            Self::Raw(message) | Self::Submission(SubmissionError::Rejected(message)) => {
                message.trim().is_empty()
            }
            #[cfg(any(target_os = "macos", test))]
            Self::SelectionUrl(_) => false,
            Self::Submission(
                SubmissionError::Starting
                | SubmissionError::Closing
                | SubmissionError::TooManyRequests,
            )
            | Self::Text(_) => false,
        }
    }
}

impl From<String> for ErrorMessage {
    fn from(message: String) -> Self {
        Self::Raw(message)
    }
}

impl From<&str> for ErrorMessage {
    fn from(message: &str) -> Self {
        Self::Raw(message.to_owned())
    }
}

impl From<Text> for ErrorMessage {
    fn from(text: Text) -> Self {
        Self::Text(text)
    }
}

impl From<SubmissionError> for ErrorMessage {
    fn from(error: SubmissionError) -> Self {
        Self::Submission(error)
    }
}

#[cfg(any(target_os = "macos", test))]
impl From<crate::live::ActivationError> for ErrorMessage {
    fn from(error: crate::live::ActivationError) -> Self {
        match error {
            crate::live::ActivationError::SelectionUrl(error) => Self::SelectionUrl(error),
            crate::live::ActivationError::Submission(error) => Self::Submission(error),
        }
    }
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct ErrorAlert {
    pub id: usize,
    pub message: ErrorMessage,
}

/// Owns viewport-anchored shell feedback independent of active page layout,
/// scroll offset, and modal overlays.
#[derive(Default)]
pub struct ShellFeedback {
    next_sequence: usize,
    toast: Option<Toast>,
    error: Option<ErrorAlert>,
}

impl ShellFeedback {
    pub const fn is_empty(&self) -> bool {
        self.toast.is_none() && self.error.is_none()
    }

    pub const fn toast(&self) -> Option<Toast> {
        self.toast
    }

    pub const fn error(&self) -> Option<&ErrorAlert> {
        self.error.as_ref()
    }

    pub const fn show_toast(
        &mut self,
        message: Text,
        action: Option<(Text, Icon, Action)>,
        notifications_enabled: bool,
    ) -> Option<(usize, Duration)> {
        if !notifications_enabled {
            return None;
        }
        self.next_sequence += 1;
        let id = self.next_sequence;
        let duration = Duration::from_secs(if action.is_some() {
            ACTION_TOAST_DURATION_SECS
        } else {
            TOAST_DURATION_SECS
        });
        self.toast = Some(Toast {
            id,
            message,
            action,
        });
        Some((id, duration))
    }

    pub fn expire_toast(&mut self, id: usize) -> bool {
        if self.toast.is_some_and(|current| current.id == id) {
            self.toast = None;
            true
        } else {
            false
        }
    }

    pub const fn clear_toast(&mut self) -> bool {
        self.toast.take().is_some()
    }

    /// Surfaces an actionable error regardless of the optional completion-toast
    /// preference so rejected user actions never fail silently.
    pub fn show_error(&mut self, message: impl Into<ErrorMessage>) -> Option<usize> {
        let message = message.into();
        if message.is_empty() {
            return None;
        }
        self.next_sequence += 1;
        let id = self.next_sequence;
        self.error = Some(ErrorAlert { id, message });
        Some(id)
    }

    pub fn dismiss_error(&mut self, id: usize) -> bool {
        if self.error.as_ref().is_some_and(|current| current.id == id) {
            self.error = None;
            true
        } else {
            false
        }
    }

    pub fn clear_error(&mut self) -> bool {
        self.error.take().is_some()
    }

    pub fn clear_error_matching(&mut self, expected: &ErrorMessage) -> bool {
        if self
            .error
            .as_ref()
            .is_some_and(|current| &current.message == expected)
        {
            self.error = None;
            true
        } else {
            false
        }
    }
}

impl Desktop {
    pub fn notify(&mut self, message: Text, cx: &mut Context<Self>) {
        self.notify_with_action(message, None, cx);
    }

    pub fn notify_with_action(
        &mut self,
        message: Text,
        action: Option<(Text, Icon, Action)>,
        cx: &mut Context<Self>,
    ) {
        let enabled = cx
            .global::<crate::preferences::NotificationsSettings>()
            .choice
            .enabled();
        let Some((id, duration)) = self.feedback.show_toast(message, action, enabled) else {
            return;
        };
        cx.spawn(async move |view, cx| {
            cx.background_executor().timer(duration).await;
            let _ = view.update(cx, |this, cx| {
                if this.feedback.expire_toast(id) {
                    cx.notify();
                }
            });
        })
        .detach();
        cx.notify();
    }

    pub const fn clear_toast(&mut self) {
        self.feedback.clear_toast();
    }

    pub fn report_error(
        &mut self,
        source: &'static str,
        message: impl Into<ErrorMessage>,
        cx: &mut Context<Self>,
    ) {
        let Some(id) = self.feedback.show_error(message) else {
            return;
        };
        if let Some(alert) = self.feedback.error() {
            let detail = Language::English.error_message(&alert.message);
            tracing::warn!(
                event = "desktop.error_alert_shown",
                session = std::process::id(),
                alert_id = id,
                source,
                page = ?self.page,
                overlay_depth = self.overlays.len(),
                %detail,
            );
        }
        cx.notify();
    }

    pub fn dismiss_error(&mut self, id: usize, cx: &mut Context<Self>) {
        if self.feedback.dismiss_error(id) {
            tracing::info!(
                event = "desktop.error_alert_dismissed",
                session = std::process::id(),
                alert_id = id,
                page = ?self.page,
            );
            cx.notify();
        }
    }

    pub fn clear_error(&mut self, reason: &'static str, cx: &mut Context<Self>) {
        if self.feedback.clear_error() {
            tracing::debug!(
                event = "desktop.error_alert_cleared",
                session = std::process::id(),
                reason,
                page = ?self.page,
            );
            cx.notify();
        }
    }

    pub fn clear_matching_error(
        &mut self,
        expected: impl Into<ErrorMessage>,
        reason: &'static str,
        cx: &mut Context<Self>,
    ) {
        let expected = expected.into();
        if self.feedback.clear_error_matching(&expected) {
            tracing::debug!(
                event = "desktop.error_alert_cleared",
                session = std::process::id(),
                reason,
                page = ?self.page,
            );
            cx.notify();
        }
    }

    pub(crate) fn shell_feedback_layer(&self, theme: Theme, cx: &Context<Self>) -> Div {
        let toast = self.feedback.toast();
        let error = self.feedback.error();
        // Anchor dismissible errors at the bottom of the stack so expiring
        // toasts above never shift the close button under the pointer.
        column()
            .absolute()
            .bottom(px(FEEDBACK_BOTTOM_OFFSET))
            .right(px(FEEDBACK_RIGHT_OFFSET))
            .items_end()
            .gap(px(FEEDBACK_STACK_GAP))
            .when_some(toast, |stack, toast| {
                stack.child(Self::toast_banner(theme, toast, cx))
            })
            .when_some(error, |stack, alert| {
                stack.child(Self::error_alert_banner(theme, alert, cx))
            })
    }

    fn toast_banner(theme: Theme, toast: Toast, cx: &Context<Self>) -> impl IntoElement {
        let locale = language(cx);
        let has_action = toast.action.is_some();
        let reveal_ms = if cx.reduce_motion() {
            1
        } else {
            FEEDBACK_REVEAL_MS
        };
        row()
            .id(("toast-banner", toast.id))
            .role(Role::Status)
            .pl(px(if has_action { 18. } else { 20. }))
            .pr(px(if has_action { 4. } else { 20. }))
            .py(px(if has_action { 8. } else { 14. }))
            .rounded(px(16.))
            .bg(theme.notification_surface())
            .border_1()
            .border_color(theme.notification_border())
            .shadow_sm()
            .occlude()
            .on_mouse_down(MouseButton::Left, |_, _, cx| cx.stop_propagation())
            .child(
                row()
                    .gap(px(10.))
                    .child(icon(Icon::Check, 18.).text_color(theme.accent_text()))
                    .child(
                        theme
                            .label(locale.text(toast.message), 15.)
                            .text_color(theme.accent_text()),
                    ),
            )
            .when_some(toast.action, |el, (label, symbol, action)| {
                el.child(
                    gpui::div()
                        .ml(px(16.))
                        .mr(px(2.))
                        .w(px(1.))
                        .h(px(16.))
                        .bg(theme.notification_border()),
                )
                .child(
                    Self::button(
                        ("toast-action", toast.id),
                        locale.text(label),
                        symbol,
                        ButtonStyle::Quiet,
                        action,
                        cx,
                    )
                    .compact(),
                )
            })
            .with_animation(
                ("toast", toast.id),
                Animation::new(Duration::from_millis(reveal_ms)).with_easing(ease_out_quint()),
                gpui::Styled::opacity,
            )
    }

    fn error_alert_banner(
        theme: Theme,
        alert: &ErrorAlert,
        cx: &Context<Self>,
    ) -> impl IntoElement {
        let locale = language(cx);
        let id = alert.id;
        let reveal_ms = if cx.reduce_motion() {
            1
        } else {
            FEEDBACK_REVEAL_MS
        };
        row()
            .id(("error-alert", id))
            .role(Role::Alert)
            .max_w(px(ERROR_ALERT_MAX_WIDTH))
            .pl(px(18.))
            .pr(px(8.))
            .py(px(10.))
            .gap(px(12.))
            .rounded(px(16.))
            .bg(theme.error_notification_surface())
            .border_1()
            .border_color(theme.error_notification_border())
            .shadow_sm()
            .occlude()
            .on_mouse_down(MouseButton::Left, |_, _, cx| cx.stop_propagation())
            .child(
                row()
                    .gap(px(10.))
                    .min_w_0()
                    .flex_shrink(1.)
                    .child(icon(Icon::Alert, 18.).text_color(Tone::Rose.text(theme)))
                    .child(
                        theme
                            .label(locale.error_message(&alert.message), 14.)
                            .line_height(px(20.))
                            .text_color(Tone::Rose.text(theme))
                            .min_w_0()
                            .flex_shrink(1.),
                    ),
            )
            .child(
                Button::new(("dismiss-error-alert", id), "")
                    .icon(Icon::Close)
                    .style(ButtonStyle::Ghost)
                    .compact()
                    .tooltip(locale.text(Text::CloseNotice))
                    .on_press(cx.listener(move |this, (), _, cx| {
                        this.dismiss_error(id, cx);
                    })),
            )
            .with_animation(
                ("error-alert-reveal", id),
                Animation::new(Duration::from_millis(reveal_ms)).with_easing(ease_out_quint()),
                gpui::Styled::opacity,
            )
    }
}
