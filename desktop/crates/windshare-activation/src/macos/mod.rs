pub(crate) mod notify;
pub mod open_urls;
mod scope;
pub mod services;
#[cfg(feature = "window")]
pub(crate) mod window;

pub use crate::{macos_urls::SelectionUrlError, unix::scope::InstanceOwner};
pub use open_urls::parse_open_urls;
pub use scope::Scope;

#[cfg(test)]
#[path = "macos_tests.rs"]
mod tests;
