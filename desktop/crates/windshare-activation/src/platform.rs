use crate::{
    Activation, ActivationToken, DispatchEnvelope, Reply, Request,
    launch::{LaunchOrigin, StartupFeedback},
};
#[cfg(feature = "window")]
use raw_window_handle::{HasDisplayHandle, HasWindowHandle};
use std::path::Path;

#[cfg(windows)]
pub type Scope = crate::windows::Scope;
#[cfg(target_os = "linux")]
pub type Scope = crate::linux::Scope;
#[cfg(target_os = "macos")]
pub type Scope = crate::macos::Scope;
#[cfg(not(any(windows, target_os = "linux", target_os = "macos")))]
#[derive(Clone, Debug)]
pub struct Scope;

#[cfg(windows)]
pub type InstanceOwner = crate::windows::InstanceOwner;
#[cfg(target_os = "linux")]
pub type InstanceOwner = crate::linux::InstanceOwner;
#[cfg(target_os = "macos")]
pub type InstanceOwner = crate::macos::InstanceOwner;
#[cfg(not(any(windows, target_os = "linux", target_os = "macos")))]
pub struct InstanceOwner;

#[cfg(not(any(windows, target_os = "linux", target_os = "macos")))]
impl Scope {
    /// # Errors
    /// Always succeeds on platforms without single-instance IPC coordination.
    pub fn current() -> anyhow::Result<Self> {
        Ok(Self)
    }

    /// # Errors
    /// Always elects the current process on platforms without single-instance IPC coordination.
    pub fn elect(&self) -> anyhow::Result<Option<InstanceOwner>> {
        Ok(Some(InstanceOwner))
    }
}

pub struct Server {
    #[cfg(any(windows, target_os = "linux", target_os = "macos"))]
    _inner: crate::server::Server,
}

impl Server {
    /// Starts the single-instance activation listener for the active platform.
    /// # Errors
    /// Returns listener binding or worker startup errors.
    pub fn start(
        scope: Scope,
        receive: impl Fn(Request) -> Reply + Send + 'static,
    ) -> anyhow::Result<Self> {
        #[cfg(any(windows, target_os = "linux", target_os = "macos"))]
        {
            Ok(Self {
                _inner: crate::server::Server::start_transport(scope, receive)?,
            })
        }
        #[cfg(not(any(windows, target_os = "linux", target_os = "macos")))]
        {
            let _ = (scope, receive);
            Ok(Self {})
        }
    }
}

/// Captures a startup foreground activation token supplied by the desktop environment.
// On Linux this reads `std::env::var`; keep a uniform non-const signature across platforms.
#[allow(clippy::missing_const_for_fn)]
pub fn startup_activation_token() -> Option<ActivationToken> {
    #[cfg(target_os = "linux")]
    {
        crate::linux::env_activation_token()
    }
    #[cfg(not(target_os = "linux"))]
    {
        None
    }
}

/// How [`deliver`] launches a fresh owner process when no running instance is available.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct OwnerLaunch<'a> {
    pub executable: &'a Path,
    pub(crate) origin: LaunchOrigin,
    pub(crate) startup_feedback: StartupFeedback,
    pub compact: bool,
}

impl<'a> OwnerLaunch<'a> {
    pub const fn new(executable: &'a Path) -> Self {
        Self::from_invocation(executable, LaunchOrigin::Desktop)
    }

    pub const fn from_invocation(executable: &'a Path, origin: LaunchOrigin) -> Self {
        Self {
            executable,
            origin,
            startup_feedback: match origin {
                LaunchOrigin::Desktop => StartupFeedback::Application,
                LaunchOrigin::InstalledCli(_) => StartupFeedback::Launcher,
            },
            compact: false,
        }
    }

    #[must_use]
    pub const fn with_compact(mut self, compact: bool) -> Self {
        self.compact = compact;
        self
    }
}

/// Delivers an activation to the single running application instance, launching one if needed.
/// # Errors
/// Returns an explicit failure if acceptance cannot be confirmed before the deadline.
pub fn deliver(
    scope: &Scope,
    activation: &Activation,
    activation_token: Option<ActivationToken>,
    launch: OwnerLaunch<'_>,
) -> anyhow::Result<()> {
    #[cfg(any(windows, target_os = "linux", target_os = "macos"))]
    {
        crate::delivery::deliver(scope, activation, activation_token, launch)
    }
    #[cfg(not(any(windows, target_os = "linux", target_os = "macos")))]
    {
        let _ = (scope, activation, activation_token, launch);
        anyhow::bail!("Single-instance delivery is not supported on this platform")
    }
}

/// Acknowledged `--dispatch <endpoint>` shell handoff ready to claim single-instance
/// ownership in-place on cold start or forward to an already-running instance.
#[derive(Debug)]
pub struct DispatchHandoff {
    pub scope: Scope,
    pub envelope: DispatchEnvelope,
}

impl DispatchHandoff {
    /// Records receipt of the shell handoff once application logging is initialized.
    pub fn log_received(&self) {
        tracing::info!(
            event = "activation.dispatcher_received",
            source = ?self.envelope.activation.source(),
            has_token = self.envelope.activation_token.is_some()
        );
    }
}

/// Receives and acknowledges a `--dispatch <endpoint>` shell handoff without spawning
/// a second application process, allowing the caller to elect in-place on cold start.
/// # Errors
/// Returns pre-handoff transport, validation, detachment, or acknowledgment failures.
pub fn receive_dispatch(endpoint: &str) -> anyhow::Result<DispatchHandoff> {
    #[cfg(windows)]
    {
        crate::windows::dispatch::receive(endpoint)
    }
    #[cfg(target_os = "linux")]
    {
        crate::linux::dispatch::receive_and_detach(endpoint)
    }
    #[cfg(not(any(windows, target_os = "linux")))]
    {
        let _ = endpoint;
        anyhow::bail!("Native file-manager dispatch is not supported on this platform")
    }
}

/// Why the application is asking the platform to bring its main window to the foreground.
///
/// `External(None)` and `InAppRecovery` currently share the same tokenless focus-recovery
/// policy on every platform, but stay distinct so telemetry and future platform policies
/// can tell external activations apart from in-app recovery.
#[cfg(feature = "window")]
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum PresentTrigger<'a> {
    /// Initial window creation during a cold launch.
    ColdStart,
    /// Single-instance activation forwarded from another process, optionally carrying a
    /// compositor-issued foreground token (such as Wayland `XDG_ACTIVATION_TOKEN`).
    External(Option<&'a ActivationToken>),
    /// In-app share completion (picker or drag-and-drop) whose window may have lost focus.
    InAppRecovery,
}

#[cfg(feature = "window")]
impl PresentTrigger<'_> {
    pub const fn label(self) -> &'static str {
        match self {
            Self::ColdStart => "cold_start",
            Self::External(Some(_)) => "external_with_token",
            Self::External(None) => "external",
            Self::InAppRecovery => "in_app_recovery",
        }
    }
}

/// Outcome returned by [`present_window`] indicating whether callers should still
/// trigger GPUI's generic window and application activation fallback.
#[cfg(feature = "window")]
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum PresentAction {
    /// Native presentation either completed or intentionally suppressed activation.
    Handled,
    /// Callers should fall back to GPUI window/application activation.
    FallbackActivate,
}

#[cfg(feature = "window")]
impl PresentAction {
    pub const fn label(self) -> &'static str {
        match self {
            Self::Handled => "handled",
            Self::FallbackActivate => "fallback_activate",
        }
    }
}

/// Presents the application's native window according to platform foreground policy.
#[cfg(feature = "window")]
pub fn present_window<W: HasWindowHandle + HasDisplayHandle>(
    window: &W,
    trigger: PresentTrigger<'_>,
    is_foreground: bool,
) -> PresentAction {
    #[cfg(windows)]
    {
        // `windows::window::present` is idempotent on already-foreground windows and avoids
        // GPUI's asynchronous `WM_ACTIVATE` lag, so never gate it on `is_foreground` or fall
        // back to GPUI's `activate_window()` (which injects synthetic `SendInput(VK_MENU)`).
        let _ = is_foreground;
        match window.window_handle().map(|handle| handle.as_raw()) {
            Ok(raw_window_handle::RawWindowHandle::Win32(handle)) => {
                crate::windows::window::present(handle.hwnd.get(), trigger.label());
            }
            Ok(other) => {
                tracing::warn!(
                    event = "activation.window_present_unavailable",
                    trigger = trigger.label(),
                    handle = ?other
                );
            }
            Err(error) => {
                tracing::warn!(
                    event = "activation.window_present_unavailable",
                    trigger = trigger.label(),
                    %error
                );
            }
        }
        PresentAction::Handled
    }
    #[cfg(target_os = "linux")]
    {
        crate::linux::window::present(window, trigger, is_foreground)
    }
    #[cfg(target_os = "macos")]
    {
        crate::macos::window::present(window, trigger, is_foreground)
    }
    #[cfg(not(any(windows, target_os = "linux", target_os = "macos")))]
    {
        let _ = window;
        let action = default_present_action(trigger, is_foreground);
        tracing::debug!(
            event = "activation.window_present_policy",
            platform = "default",
            trigger = trigger.label(),
            is_foreground,
            action = action.label()
        );
        action
    }
}

#[cfg(all(feature = "window", any(not(any(windows, target_os = "linux")), test)))]
pub const fn default_present_action(
    trigger: PresentTrigger<'_>,
    is_foreground: bool,
) -> PresentAction {
    match trigger {
        PresentTrigger::ColdStart => PresentAction::FallbackActivate,
        PresentTrigger::External(_) | PresentTrigger::InAppRecovery => {
            if is_foreground {
                PresentAction::Handled
            } else {
                PresentAction::FallbackActivate
            }
        }
    }
}

/// Displays a visible pre-window launch failure immediately before process exit.
///
/// On Windows this shows an in-process modal `MessageBoxW`. On macOS this shows a
/// modal `NSAlert`. On Linux it spawns a desktop dialog or notification helper
/// without blocking or reaping, relying on imminent process exit so PID 1 / the
/// user subreaper adopts and reaps the helper. Long-lived Linux hosts must use
/// `linux::notify::spawn_failure_dialog` and reap the returned child explicitly.
pub fn show_failure_before_exit(message: &str) {
    #[cfg(windows)]
    crate::windows::show_failure(message);
    #[cfg(target_os = "linux")]
    crate::linux::notify::show_failure_before_exit(message);
    #[cfg(target_os = "macos")]
    crate::macos::notify::show_failure_before_exit(message);
    #[cfg(not(any(windows, target_os = "linux", target_os = "macos")))]
    let _ = message;
}

#[cfg(all(test, feature = "window"))]
#[path = "platform_tests.rs"]
mod tests;
