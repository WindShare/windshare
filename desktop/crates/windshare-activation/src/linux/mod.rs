pub mod dispatch;
pub mod notify;
mod process;
mod scope;
mod socket;
pub mod window;

pub use scope::{InstanceOwner, Scope};

#[cfg(test)]
#[path = "server_tests.rs"]
mod server_tests;
#[cfg(test)]
#[path = "socket_tests.rs"]
mod tests;

pub const ACTIVATION_TOKEN_ENV: &str = "XDG_ACTIVATION_TOKEN";

/// Captures a Wayland activation token supplied by the desktop shell or file manager.
pub fn env_activation_token() -> Option<crate::ActivationToken> {
    std::env::var(ACTIVATION_TOKEN_ENV)
        .ok()
        .and_then(crate::ActivationToken::parse)
}
