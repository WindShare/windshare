pub mod bundle;
mod config;
pub use config::{ConfigConflict, ConfigRequirement};
#[cfg(target_os = "macos")]
mod exit_watch;
#[cfg(target_os = "macos")]
mod launch_services;
#[cfg(target_os = "macos")]
pub(crate) mod notify;
#[cfg(target_os = "macos")]
pub mod open_urls;
#[cfg(target_os = "macos")]
mod scope;
#[cfg(target_os = "macos")]
pub mod services;
#[cfg(all(target_os = "macos", feature = "window"))]
pub mod termination;
mod urls;
#[cfg(all(target_os = "macos", feature = "window"))]
pub(crate) mod window;

#[cfg(target_os = "macos")]
pub use crate::unix::scope::InstanceOwner;
#[cfg(target_os = "macos")]
pub use open_urls::parse_open_urls;
#[cfg(target_os = "macos")]
pub use scope::Scope;
pub use urls::SelectionUrlError;

#[cfg(all(target_os = "macos", test))]
#[path = "macos_tests.rs"]
mod tests;
