use crate::{
    desktop::Desktop,
    layout::page_gutter,
    live::SubmissionError,
    localization::{Language, Text, language},
    model::{Action, Page},
    motion::lerp,
};
use gpui::{
    Animation, AnimationExt, Context, Div, MouseButton, Role, Window, ease_out_quint, prelude::*,
    px,
};
use std::{sync::Arc, time::Duration};
use windshare_ui::{Button, ButtonStyle, Icon, Theme, Tone, column, icon, row};

mod host;
mod refresh;

pub use host::CommandNotice;
pub use refresh::RuntimeNotice;

#[cfg(test)]
#[path = "feedback_tests.rs"]
mod tests;

const TOAST_DURATION_SECS: u64 = 4;
const ACTION_TOAST_DURATION_SECS: u64 = 5;
const TOAST_SLIDE_DISTANCE: f32 = 8.;
const WORKSPACE_ERROR_TOP_PADDING: f32 = 4.;
const WORKSPACE_ERROR_BOTTOM_PADDING: f32 = 8.;
const OVERLAY_ERROR_TOP_OFFSET: f32 = 12.;
const OVERLAY_ERROR_HORIZONTAL_MARGIN: f32 = 24.;
const ERROR_ALERT_MAX_WIDTH: f32 = 520.;
const ERROR_ALERT_LINE_HEIGHT: f32 = 20.;
const PROMPT_ALERT_MAX_LINES: f32 = 6.;
const FEEDBACK_REVEAL_MS: u64 = 280;

#[derive(Clone, Copy, PartialEq, Eq)]
pub enum ToastAnchor {
    Window,
    ExplorerList,
}

#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub struct DownloadSummary {
    pub completed: usize,
    pub partial: usize,
    pub failed: usize,
}

#[derive(Clone, Copy, Debug)]
pub enum ToastMessage {
    Text(Text),
    DownloadSummary(DownloadSummary),
}

impl From<Text> for ToastMessage {
    fn from(value: Text) -> Self {
        Self::Text(value)
    }
}

impl ToastMessage {
    const fn icon(self) -> Icon {
        match self {
            Self::Text(Text::DownloadFailedToast | Text::DownloadPartialToast) => Icon::Alert,
            Self::DownloadSummary(summary) if summary.partial > 0 || summary.failed > 0 => {
                Icon::Alert
            }
            Self::Text(Text::RetainedScanRequested) => Icon::Refresh,
            _ => Icon::Check,
        }
    }

    fn label(self, locale: Language) -> gpui::SharedString {
        match self {
            Self::Text(text) => locale.text(text).into(),
            Self::DownloadSummary(summary) => locale.download_summary(summary).into(),
        }
    }
}

#[derive(Clone)]
pub enum ToastAction {
    Dispatch(Text, Icon, Action),
    // The transfer may be dismissed or retried while its completion is still visible.
    RevealReceived(Arc<str>),
}

impl ToastAction {
    fn button(self, toast_id: usize, locale: Language, cx: &Context<Desktop>) -> Button {
        let id = ("toast-action", toast_id);
        match self {
            Self::Dispatch(label, symbol, action) => Desktop::button(
                id,
                locale.text(label),
                symbol,
                ButtonStyle::Quiet,
                action,
                cx,
            ),
            Self::RevealReceived(target) => Button::new(id, locale.text(Text::OpenFolder))
                .icon(Icon::Folder)
                .style(ButtonStyle::Quiet)
                .on_press(cx.listener(move |this, (), _, cx| {
                    tracing::info!(
                        operation = "desktop.reveal_received",
                        session = std::process::id(),
                        toast_id,
                    );
                    this.reveal_received_path(&target, cx);
                })),
        }
    }
}

#[derive(Clone)]
struct Toast {
    id: usize,
    message: ToastMessage,
    action: Option<ToastAction>,
}

/// Actionable error payload rendered in the active desktop language on every frame.
#[derive(Clone, Debug, PartialEq, Eq)]
pub enum ErrorMessage {
    SelectionUrl(windshare_activation::macos::SelectionUrlError),
    IntentValidation(windshare_activation::IntentValidationError),
    Submission(SubmissionError),
    Repeat(windshare_host::RepeatError),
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
            Self::Text(_) | Self::Raw(_) => None,
        }
    }

    fn is_empty(&self) -> bool {
        match self {
            Self::Raw(message) => message.trim().is_empty(),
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
    Share,
    DownloadDirectory,
    ReceiveSelection,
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
            Self::Share
            | Self::ReceiveSelection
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
    local_error: Option<ErrorAlert>,
    host_failures: Vec<host::HostFailure>,
    receive_focus: host::ReceiveFocus,
    pub(crate) refreshes: refresh::RefreshNotices,
}

impl ShellFeedback {
    #[cfg(test)]
    pub const fn is_empty(&self) -> bool {
        self.toast.is_none() && self.local_error.is_none() && self.host_failures.is_empty()
    }

    fn toast(&self) -> Option<Toast> {
        self.toast.clone()
    }

    const fn local_error(&self) -> Option<&ErrorAlert> {
        self.local_error.as_ref()
    }

    pub fn show_toast(
        &mut self,
        message: impl Into<ToastMessage>,
        action: Option<ToastAction>,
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
            message: message.into(),
            action,
        });
        Some((id, duration))
    }

    pub fn expire_toast(&mut self, id: usize) -> bool {
        if self.toast.as_ref().is_some_and(|current| current.id == id) {
            self.toast = None;
            true
        } else {
            false
        }
    }

    pub fn clear_toast(&mut self) -> bool {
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
        let id = self.begin_alert();
        self.local_error = Some(ErrorAlert { id, scope, message });
        Some(id)
    }

    pub fn dismiss_error(&mut self, id: usize) -> bool {
        if self
            .visible_error()
            .is_some_and(|current| current.id() == id)
        {
            self.dismiss_active_error();
            true
        } else {
            false
        }
    }

    pub fn clear_error_for(&mut self, scope: ErrorScope) -> Option<usize> {
        let alert = self.local_error.as_ref()?;
        if alert.scope != scope {
            return None;
        }
        self.local_error.take().map(|cleared| cleared.id)
    }

    pub fn clear_error_on_navigate(&mut self, from: Page, to: Page) -> Option<(usize, ErrorScope)> {
        if from != to {
            self.leave_page(to);
        }
        let alert = self.local_error.as_ref()?;
        if alert.scope.survives_navigation(from, to) {
            return None;
        }
        self.local_error
            .take()
            .map(|cleared| (cleared.id, cleared.scope))
    }
}

impl Desktop {
    pub fn notify(&mut self, message: Text, cx: &mut Context<Self>) {
        self.notify_with_action(message, None, cx);
    }

    pub fn notify_with_action(
        &mut self,
        message: impl Into<ToastMessage>,
        action: Option<ToastAction>,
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

    pub fn clear_toast(&mut self) {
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
        if let Some(alert) = self.feedback.local_error() {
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
}

#[derive(Clone, Copy, PartialEq, Eq)]
enum AlertHost {
    Desktop,
    Prompt,
}

impl windshare_ui::PromptHost for Desktop {
    fn prompt_alert(&self, theme: Theme, cx: &Context<Self>) -> Option<gpui::AnyElement> {
        self.error_alert_banner(AlertHost::Prompt, theme, cx)
    }

    fn dismiss_active_alert(&mut self, cx: &mut Context<Self>) -> bool {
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
}

impl Desktop {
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

    pub(crate) fn clear_feedback_on_navigate(
        &mut self,
        from: Page,
        to: Page,
        cx: &mut Context<Self>,
    ) {
        let destination = match self.feedback.toast().and_then(|toast| toast.action) {
            Some(ToastAction::Dispatch(_, _, Action::Navigate(page))) => Some(page),
            Some(ToastAction::Dispatch(_, _, Action::ViewDownloadResults)) => Some(Page::Transfers),
            _ => None,
        };
        if destination == Some(to) {
            self.clear_toast();
        }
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

    // GPUI draws the prompt after the root, even above another overlay.
    // Rendering the alert here as well would duplicate it underneath the backdrop.
    fn desktop_alert(
        &self,
        window: &Window,
        theme: Theme,
        cx: &Context<Self>,
    ) -> Option<gpui::AnyElement> {
        if window.has_active_prompt() {
            return None;
        }
        self.error_alert_banner(AlertHost::Desktop, theme, cx)
    }

    /// Renders active action errors in-flow between the titlebar and active workspace
    /// body when no modal is open so they never scroll off-screen or cover titlebar
    /// drag handles, section tabs, or Receive Explorer footer actions.
    pub(crate) fn workspace_error_banner(
        &self,
        theme: Theme,
        compact: bool,
        window: &Window,
        cx: &Context<Self>,
    ) -> Option<Div> {
        if !self.overlays.is_empty() {
            return None;
        }
        let alert = self.desktop_alert(window, theme, cx)?;
        Some(
            column()
                .flex_shrink_0()
                .w_full()
                .items_center()
                .px(px(page_gutter(compact)))
                .pt(px(WORKSPACE_ERROR_TOP_PADDING))
                .pb(px(WORKSPACE_ERROR_BOTTOM_PADDING))
                .child(alert),
        )
    }

    /// Elevates active action errors above open modal overlays so rejections arriving
    /// while a dialog is visible stay legible and dismissible without closing the dialog.
    pub(crate) fn overlay_error_banner(
        &self,
        theme: Theme,
        window: &Window,
        cx: &Context<Self>,
    ) -> Option<Div> {
        if self.overlays.is_empty() {
            return None;
        }
        let alert = self.desktop_alert(window, theme, cx)?;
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
                .child(alert),
        )
    }

    pub(crate) fn toast_at(
        &self,
        anchor: ToastAnchor,
        theme: Theme,
        cx: &Context<Self>,
    ) -> Option<impl IntoElement> {
        let toast = self.feedback.toast()?;
        // A modal covers the list, so its notifications must stay above the backdrop.
        let active = if self.page == Page::Receive
            && self.overlays.is_empty()
            && self.active_native_explorer_session(cx).is_some()
        {
            ToastAnchor::ExplorerList
        } else {
            ToastAnchor::Window
        };
        (anchor == active).then(|| Self::toast_banner(theme, toast, anchor, cx))
    }

    fn toast_banner(
        theme: Theme,
        toast: Toast,
        anchor: ToastAnchor,
        cx: &Context<Self>,
    ) -> impl IntoElement {
        let locale = language(cx);
        let has_action = toast.action.is_some();
        let symbol = toast.message.icon();
        let reduce_motion = cx.reduce_motion();
        let reveal_ms = if reduce_motion { 1 } else { FEEDBACK_REVEAL_MS };
        row()
            .id(("toast-banner", toast.id))
            .role(Role::Status)
            .relative()
            .min_w_0()
            .pl(px(if has_action { 18. } else { 20. }))
            .pr(px(if has_action { 4. } else { 20. }))
            .py(px(if has_action { 8. } else { 14. }))
            .rounded(px(16.))
            .bg(theme.notification_surface())
            .border_1()
            .border_color(theme.notification_border())
            .shadow_sm()
            .map(|el| match anchor {
                ToastAnchor::Window => el.occlude(),
                ToastAnchor::ExplorerList => el.block_mouse_except_scroll(),
            })
            .on_mouse_down(MouseButton::Left, |_, _, cx| cx.stop_propagation())
            .child(
                row()
                    .min_w_0()
                    .gap(px(10.))
                    .child(icon(symbol, 18.).text_color(theme.accent_text()))
                    .child(
                        theme
                            .label(toast.message.label(locale), 15.)
                            .min_w_0()
                            .text_color(theme.accent_text()),
                    ),
            )
            .when_some(toast.action, |el, action| {
                el.child(
                    gpui::div()
                        .ml(px(16.))
                        .mr(px(2.))
                        .w(px(1.))
                        .h(px(16.))
                        .bg(theme.notification_border()),
                )
                .child(action.button(toast.id, locale, cx).compact())
            })
            .with_animation(
                ("toast", toast.id),
                Animation::new(Duration::from_millis(reveal_ms)).with_easing(ease_out_quint()),
                move |el, delta| {
                    let el = el.opacity(delta);
                    if reduce_motion {
                        el
                    } else {
                        el.top(px(lerp(TOAST_SLIDE_DISTANCE, 0., delta)))
                    }
                },
            )
    }

    fn error_alert_banner(
        &self,
        host: AlertHost,
        theme: Theme,
        cx: &Context<Self>,
    ) -> Option<gpui::AnyElement> {
        let alert = self.feedback.present_error()?;
        let locale = language(cx);
        let id = alert.id();
        let reveal_ms = if cx.reduce_motion() {
            1
        } else {
            FEEDBACK_REVEAL_MS
        };
        let model = match &self.runtime {
            crate::live::Runtime::Native(session) => Some(session.model(cx).as_ref()),
            crate::live::Runtime::Preview(_) => None,
        };
        let message = theme
            .label(alert.message(locale, model), 14.)
            .line_height(px(ERROR_ALERT_LINE_HEIGHT))
            .text_color(Tone::Rose.text(theme))
            .min_w_0()
            .flex_shrink(1.);
        // Keep the close button reachable even if a raw error spans many lines.
        let message = match host {
            AlertHost::Desktop => message.into_any_element(),
            AlertHost::Prompt => message
                .id(("prompt-alert-message", id))
                .max_h(px(PROMPT_ALERT_MAX_LINES * ERROR_ALERT_LINE_HEIGHT))
                .overflow_y_scroll()
                .into_any_element(),
        };
        let banner = row()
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
            // The close button disappears on click. Keep keyboard focus on the
            // current control so the prompt's Tab cycle and Esc stay intact.
            .when(host == AlertHost::Prompt, |banner| {
                banner.capture_any_mouse_down(|_, window, _| window.prevent_default())
            })
            .on_mouse_down(MouseButton::Left, |_, _, cx| cx.stop_propagation())
            .child(
                row()
                    .gap(px(10.))
                    .min_w_0()
                    .flex_shrink(1.)
                    .child(icon(Icon::Alert, 18.).text_color(Tone::Rose.text(theme)))
                    .child(message),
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
            );
        Some(banner.into_any_element())
    }
}
