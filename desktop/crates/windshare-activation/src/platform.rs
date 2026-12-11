use crate::{Activation, ActivationToken, DispatchEnvelope, Reply, Request};
#[cfg(feature = "window")]
use raw_window_handle::{HasDisplayHandle, HasWindowHandle};
use std::path::Path;

#[cfg(windows)]
pub type Scope = crate::windows::Scope;
#[cfg(target_os = "linux")]
pub type Scope = crate::linux::Scope;
#[cfg(not(any(windows, target_os = "linux")))]
#[derive(Clone, Debug)]
pub struct Scope;

#[cfg(windows)]
pub type InstanceOwner = crate::windows::InstanceOwner;
#[cfg(target_os = "linux")]
pub type InstanceOwner = crate::linux::InstanceOwner;
#[cfg(not(any(windows, target_os = "linux")))]
pub struct InstanceOwner;

#[cfg(not(any(windows, target_os = "linux")))]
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
    #[cfg(any(windows, target_os = "linux"))]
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
        #[cfg(any(windows, target_os = "linux"))]
        {
            Ok(Self {
                _inner: crate::server::Server::start_transport(scope, receive)?,
            })
        }
        #[cfg(not(any(windows, target_os = "linux")))]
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

/// Delivers an activation to the single running application instance, launching one if needed.
/// # Errors
/// Returns an explicit failure if acceptance cannot be confirmed before the deadline.
pub fn deliver(
    scope: &Scope,
    activation: &Activation,
    activation_token: Option<ActivationToken>,
    executable: &Path,
) -> anyhow::Result<()> {
    #[cfg(any(windows, target_os = "linux"))]
    {
        crate::dispatch::deliver(scope, activation, activation_token, executable)
    }
    #[cfg(not(any(windows, target_os = "linux")))]
    {
        let _ = (scope, activation, activation_token, executable);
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

/// Reports whether a newly opened cold-start window needs an explicit deferred
/// native presentation after GPUI creates the window.
///
/// On Windows, Explorer shell launches pass foreground permission via
/// `AllowSetForegroundWindow` before the window exists and GPUI's
/// `App::activate` is a no-op, so deferring [`present_window`] provides the
/// `SetForegroundWindow` fallback and records `activation.window_presented`.
/// On Linux Wayland, GPUI consumes the single-use `XDG_ACTIVATION_TOKEN`
/// during initial window creation, so a follow-up tokenless presentation would
/// compete with startup activation.
#[cfg(feature = "window")]
pub const fn needs_cold_start_presentation() -> bool {
    cfg!(windows)
}

/// Presents the application's native window using platform-specific foreground APIs.
///
/// Returns `true` when the platform handled presentation and callers should skip
/// issuing a competing fallback activation request.
#[cfg(feature = "window")]
pub fn present_window<W: HasWindowHandle + HasDisplayHandle>(
    window: &W,
    activation_token: Option<&ActivationToken>,
) -> bool {
    #[cfg(windows)]
    {
        let _ = activation_token;
        if let Ok(raw_window_handle::RawWindowHandle::Win32(handle)) =
            window.window_handle().map(|handle| handle.as_raw())
        {
            crate::windows::window::present(handle.hwnd.get());
            return true;
        }
        false
    }
    #[cfg(target_os = "linux")]
    {
        crate::linux::window::present(window, activation_token)
    }
    #[cfg(not(any(windows, target_os = "linux")))]
    {
        let _ = (window, activation_token);
        false
    }
}

/// Displays a visible pre-window launch failure immediately before process exit.
///
/// On Windows this shows an in-process modal `MessageBoxW`. On Linux it spawns a
/// desktop dialog or notification helper without blocking or reaping, relying on
/// imminent process exit so PID 1 / the user subreaper adopts and reaps the helper.
/// Long-lived Linux hosts must use `linux::notify::spawn_failure_dialog` and reap
/// the returned child explicitly.
pub fn show_failure_before_exit(message: &str) {
    #[cfg(windows)]
    crate::windows::show_failure(message);
    #[cfg(target_os = "linux")]
    crate::linux::notify::show_failure_before_exit(message);
    #[cfg(not(any(windows, target_os = "linux")))]
    let _ = message;
}
