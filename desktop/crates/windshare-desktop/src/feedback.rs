use crate::{
    desktop::Desktop,
    layout::page_gutter,
    live::SubmissionError,
    localization::{Language, Text, language},
    model::{Action, Page},
    motion::lerp,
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
const TOAST_ENTER_BOTTOM: f32 = 44.;
const TOAST_BOTTOM_OFFSET: f32 = 52.;
const TOAST_RIGHT_OFFSET: f32 = 32.;
const WORKSPACE_ERROR_TOP_PADDING: f32 = 4.;
const WORKSPACE_ERROR_BOTTOM_PADDING: f32 = 8.;
const OVERLAY_ERROR_TOP_OFFSET: f32 = 12.;
const OVERLAY_ERROR_HORIZONTAL_MARGIN: f32 = 24.;
const ERROR_ALERT_MAX_WIDTH: f32 = 520.;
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
    SelectionUrl(windshare_activation::macos::SelectionUrlError),
    IntentValidation(windshare_activation::IntentValidationError),
    Submission(SubmissionError),
    Repeat(windshare_host::RepeatError),
    Host(Vec<(windshare_host::HostAction, Box<windshare_host::Failure>)>),
    Text(Text),
    Raw(String),
}

impl ErrorMessage {
    const fn reason(&self) -> Option<&'static str> {
        match self {
            Self::SelectionUrl(error) => Some(error.reason()),
            Self::IntentValidation(error) => Some(error.reason()),
            Self::Submission(error) => Some(error.reason()),
            Self::Repeat(error) => Some(error.reason()),
            Self::Host(_) | Self::Text(_) | Self::Raw(_) => None,
        }
    }

    fn is_empty(&self) -> bool {
        match self {
            Self::Raw(message) => message.trim().is_empty(),
            Self::Host(failures) => failures.is_empty(),
            Self::SelectionUrl(_)
            | Self::IntentValidation(_)
            | Self::Submission(_)
            | Self::Repeat(_)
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

impl From<windshare_activation::IntentValidationError> for ErrorMessage {
    fn from(error: windshare_activation::IntentValidationError) -> Self {
        Self::IntentValidation(error)
    }
}

impl From<SubmissionError> for ErrorMessage {
    fn from(error: SubmissionError) -> Self {
        Self::Submission(error)
    }
}

impl From<windshare_host::RepeatError> for ErrorMessage {
    fn from(error: windshare_host::RepeatError) -> Self {
        Self::Repeat(error)
    }
}

impl From<crate::live::ActivationError> for ErrorMessage {
    fn from(error: crate::live::ActivationError) -> Self {
        match error {
            crate::live::ActivationError::SelectionUrl(error) => Self::SelectionUrl(error),
            crate::live::ActivationError::Submission(error) => Self::Submission(error),
        }
    }
}

/// Identifies the user workflow that produced an actionable error alert so
/// page navigation and recovery actions clear only matching stale errors.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum ErrorScope {
    Host,
    Share,
    DownloadDirectory,
    ClipboardPaste,
    OpenDownloadDirectory,
    RevealReceivedOutput,
    OpenLogDirectory,
}

impl ErrorScope {
    /// Preserves an error across navigation only when the destination page
    /// belongs to the same troubleshooting workflow (for example, opening
    /// Settings from Receive to repair an invalid download folder).
    pub fn survives_navigation(self, from: Page, to: Page) -> bool {
        if from == to {
            return true;
        }
        match self {
            Self::Host
            | Self::Share
            | Self::ClipboardPaste
            | Self::OpenDownloadDirectory
            | Self::RevealReceivedOutput
            | Self::OpenLogDirectory => false,
            Self::DownloadDirectory => matches!(to, Page::Settings | Page::Receive),
        }
    }
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct ErrorAlert {
    pub id: usize,
    pub scope: ErrorScope,
    pub message: ErrorMessage,
}

/// Owns shell-level completion toasts and scoped actionable error alerts
/// independent of page scroll offset and optional toast preferences.
#[derive(Default)]
pub struct ShellFeedback {
    next_sequence: usize,
    toast: Option<Toast>,
    error: Option<ErrorAlert>,
}

impl ShellFeedback {
    #[cfg(test)]
    pub const fn is_empty(&self) -> bool {
        self.toast.is_none() && self.error.is_none()
    }

    pub const fn toast(&self) -> Option<Toast> {
        self.toast
    }

    pub const fn error(&self) -> Option<&ErrorAlert> {
        self.error.as_ref()
    }

    pub fn visible_host_failure(&self) -> Option<&windshare_host::Failure> {
        let ErrorMessage::Host(failures) = &self.error()?.message else {
            return None;
        };
        failures.last().map(|(_, failure)| failure.as_ref())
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
    pub fn show_error(
        &mut self,
        scope: ErrorScope,
        message: impl Into<ErrorMessage>,
    ) -> Option<usize> {
        let message = message.into();
        if message.is_empty() {
            return None;
        }
        self.next_sequence += 1;
        let id = self.next_sequence;
        self.error = Some(ErrorAlert { id, scope, message });
        Some(id)
    }

    /// Multiple commands can settle during a single GUI wakeup. Keep one
    /// dismissible alert, replacing repeated attempts at the same action.
    pub fn apply_host_events<'a>(
        &mut self,
        events: impl Iterator<Item = &'a windshare_host::ActionEvent>,
    ) {
        let mut failures = Vec::new();
        for event in events {
            let action = &event.action;
            failures.retain(|(previous, _)| !action.same_workflow(previous));
            match &event.result {
                Err(error) => failures.push((action.clone(), error.clone())),
                Ok(()) => {
                    if let Some(ErrorAlert {
                        message: ErrorMessage::Host(active),
                        ..
                    }) = &mut self.error
                    {
                        active.retain(|(previous, _)| !action.same_workflow(previous));
                        if active.is_empty() {
                            self.error = None;
                        }
                    }
                }
            }
        }
        if !failures.is_empty() {
            let id = self.show_error(ErrorScope::Host, ErrorMessage::Host(failures));
            tracing::debug!(event = "desktop.host_alert_shown", alert_id = id);
        }
    }

    pub fn dismiss_error(&mut self, id: usize) -> bool {
        if self.error.as_ref().is_some_and(|current| current.id == id) {
            self.error = None;
            true
        } else {
            false
        }
    }

    pub fn dismiss_active_error(&mut self) -> Option<usize> {
        self.error.take().map(|alert| alert.id)
    }

    pub fn clear_error_for(&mut self, scope: ErrorScope) -> Option<usize> {
        let alert = self.error.as_ref()?;
        if alert.scope != scope {
            return None;
        }
        self.error.take().map(|cleared| cleared.id)
    }

    pub fn clear_error_on_navigate(&mut self, from: Page, to: Page) -> Option<(usize, ErrorScope)> {
        let alert = self.error.as_ref()?;
        if alert.scope.survives_navigation(from, to) {
            return None;
        }
        self.error.take().map(|cleared| (cleared.id, cleared.scope))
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
        scope: ErrorScope,
        source: &'static str,
        message: impl Into<ErrorMessage>,
        cx: &mut Context<Self>,
    ) {
        let Some(id) = self.feedback.show_error(scope, message) else {
            return;
        };
        if let Some(alert) = self.feedback.error() {
            let detail = Language::English.error_message(&alert.message);
            tracing::warn!(
                event = "desktop.error_alert_shown",
                session = std::process::id(),
                alert_id = id,
                ?scope,
                source,
                page = ?self.page,
                overlay_depth = self.overlays.len(),
                reason = alert.message.reason(),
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
                trigger = "button",
                page = ?self.page,
                overlay_depth = self.overlays.len(),
            );
            cx.notify();
        }
    }

    pub(crate) fn dismiss_error_with_escape(&mut self, cx: &mut Context<Self>) -> bool {
        let Some(id) = self.feedback.dismiss_active_error() else {
            return false;
        };
        tracing::info!(
            event = "desktop.error_alert_dismissed",
            session = std::process::id(),
            alert_id = id,
            trigger = "escape",
            page = ?self.page,
            overlay_depth = self.overlays.len(),
        );
        cx.notify();
        true
    }

    pub fn clear_error_for(
        &mut self,
        scope: ErrorScope,
        reason: &'static str,
        cx: &mut Context<Self>,
    ) {
        if let Some(id) = self.feedback.clear_error_for(scope) {
            tracing::debug!(
                event = "desktop.error_alert_cleared",
                session = std::process::id(),
                alert_id = id,
                ?scope,
                reason,
                page = ?self.page,
            );
            cx.notify();
        }
    }

    pub(crate) fn clear_error_on_navigate(&mut self, from: Page, to: Page, cx: &mut Context<Self>) {
        if let Some((id, scope)) = self.feedback.clear_error_on_navigate(from, to) {
            tracing::debug!(
                event = "desktop.error_alert_cleared",
                session = std::process::id(),
                alert_id = id,
                ?scope,
                reason = "navigate",
                ?from,
                ?to,
            );
            cx.notify();
        }
    }

    /// Renders active action errors in-flow between the titlebar and active workspace
    /// body when no modal is open so they never scroll off-screen or cover titlebar
    /// drag handles, section tabs, or Receive Explorer footer actions.
    pub(crate) fn workspace_error_banner(
        &self,
        theme: Theme,
        compact: bool,
        cx: &Context<Self>,
    ) -> Option<Div> {
        if !self.overlays.is_empty() {
            return None;
        }
        let alert = self.feedback.error()?;
        Some(
            column()
                .flex_shrink_0()
                .w_full()
                .items_center()
                .px(px(page_gutter(compact)))
                .pt(px(WORKSPACE_ERROR_TOP_PADDING))
                .pb(px(WORKSPACE_ERROR_BOTTOM_PADDING))
                .child(Self::error_alert_banner(theme, alert, cx)),
        )
    }

    /// Elevates active action errors above open modal overlays so rejections arriving
    /// while a dialog is visible stay legible and dismissible without closing the dialog.
    pub(crate) fn overlay_error_banner(&self, theme: Theme, cx: &Context<Self>) -> Option<Div> {
        if self.overlays.is_empty() {
            return None;
        }
        let alert = self.feedback.error()?;
        // Only the inner alert occludes pointer events; the full-width centering row
        // remains click-through so backdrop clicks outside the banner still work.
        Some(
            row()
                .absolute()
                .top(px(OVERLAY_ERROR_TOP_OFFSET))
                .left_0()
                .right_0()
                .px(px(OVERLAY_ERROR_HORIZONTAL_MARGIN))
                .justify_center()
                .child(Self::error_alert_banner(theme, alert, cx)),
        )
    }

    pub(crate) fn toast_banner(theme: Theme, toast: Toast, cx: &Context<Self>) -> impl IntoElement {
        let locale = language(cx);
        let has_action = toast.action.is_some();
        let reduce_motion = cx.reduce_motion();
        let reveal_ms = if reduce_motion { 1 } else { FEEDBACK_REVEAL_MS };
        row()
            .id(("toast-banner", toast.id))
            .role(Role::Status)
            .absolute()
            .bottom(px(TOAST_BOTTOM_OFFSET))
            .right(px(TOAST_RIGHT_OFFSET))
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
                move |el, delta| {
                    let el = el.opacity(delta);
                    if reduce_motion {
                        el
                    } else {
                        el.bottom(px(lerp(TOAST_ENTER_BOTTOM, TOAST_BOTTOM_OFFSET, delta)))
                    }
                },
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
            .min_w_0()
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
