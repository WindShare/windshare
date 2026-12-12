pub mod dispatch;
pub mod notify;
mod process;
mod scope;
pub mod window;

pub use crate::unix::scope::InstanceOwner;
pub use scope::Scope;

#[cfg(test)]
#[path = "server_tests.rs"]
mod server_tests;
#[cfg(test)]
#[path = "socket_tests.rs"]
mod tests;

use std::ffi::OsStr;

pub const ACTIVATION_TOKEN_ENV: &str = "XDG_ACTIVATION_TOKEN";
pub(super) const WAYLAND_DISPLAY_ENV: &str = "WAYLAND_DISPLAY";
pub(super) const X11_DISPLAY_ENV: &str = "DISPLAY";

/// Captures a Wayland activation token supplied by the desktop shell or file manager.
pub fn env_activation_token() -> Option<crate::ActivationToken> {
    std::env::var(ACTIVATION_TOKEN_ENV)
        .ok()
        .and_then(crate::ActivationToken::parse)
}

/// Reports whether the current process has a Linux graphical display environment.
pub fn has_graphical_session() -> bool {
    has_graphical_session_env(
        std::env::var_os(WAYLAND_DISPLAY_ENV).as_deref(),
        std::env::var_os(X11_DISPLAY_ENV).as_deref(),
    )
}

pub(super) fn has_graphical_session_env(
    wayland_display: Option<&OsStr>,
    x11_display: Option<&OsStr>,
) -> bool {
    has_non_blank_display(wayland_display) || has_non_blank_display(x11_display)
}

fn has_non_blank_display(value: Option<&OsStr>) -> bool {
    value.is_some_and(|raw| {
        raw.to_str()
            .map_or(!raw.is_empty(), |text| !text.trim().is_empty())
    })
}
