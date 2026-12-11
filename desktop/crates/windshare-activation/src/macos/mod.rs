pub(crate) mod notify;
mod scope;
pub mod services;
#[cfg(feature = "window")]
pub(crate) mod window;

pub use crate::unix::scope::InstanceOwner;
pub use scope::Scope;

#[cfg(test)]
#[path = "macos_tests.rs"]
mod tests;
