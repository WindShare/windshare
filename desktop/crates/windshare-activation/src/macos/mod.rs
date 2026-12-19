pub mod bundle;
mod config;
pub use config::{ConfigConflict, ConfigRequirement};
#[cfg(target_os = "macos")]
mod exit_watch;
#[cfg(target_os = "macos")]
mod handoff;
#[cfg(target_os = "macos")]
mod launch_services;
#[cfg(target_os = "macos")]
pub use handoff::DockHandoff;
#[cfg(target_os = "macos")]
pub use notify::{report_handoff_failure, set_handoff_badge};
#[cfg(target_os = "macos")]
pub(crate) mod notify;
#[cfg(target_os = "macos")]
pub mod open_urls;
#[cfg(target_os = "macos")]
mod scope;
#[cfg(any(target_os = "macos", test))]
mod secondary;
#[cfg(target_os = "macos")]
pub mod services;
#[cfg(any(target_os = "macos", test))]
mod startup;
#[cfg(any(target_os = "macos", test))]
pub use startup::FailureEndpoint;
#[cfg(all(target_os = "macos", feature = "window"))]
pub mod termination;
#[cfg(all(target_os = "macos", feature = "window"))]
pub(crate) mod window;

pub use crate::file_url::SelectionUrlError;
#[cfg(target_os = "macos")]
pub use crate::unix::scope::InstanceOwner;
#[cfg(target_os = "macos")]
pub use open_urls::parse_open_urls;
#[cfg(target_os = "macos")]
pub use scope::Scope;
#[cfg(target_os = "macos")]
pub use secondary::forward_bundle_launch;

#[cfg(target_os = "macos")]
fn short_runtime_directory() -> std::path::PathBuf {
    let uid = crate::unix::scope::current_euid();
    std::path::Path::new("/private/tmp").join(format!("windshare-runtime-{uid}"))
}

/// Each drop keeps its original selection boundary until delivery.
#[derive(Debug, PartialEq, Eq)]
pub enum DockRequest {
    Reopen,
    OpenUrls(Vec<String>),
}

/// A macOS file selection is accepted or rejected as a whole.
pub type ParsedSelection = Result<Vec<std::path::PathBuf>, SelectionUrlError>;

#[cfg(all(target_os = "macos", test))]
mod launcher_tests;

#[cfg(all(target_os = "macos", test))]
#[path = "macos_tests.rs"]
mod tests;
