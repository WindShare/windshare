//! Cloudflare relay adapter. Native tests inject I/O into the same host logic.
#[cfg(any(target_arch = "wasm32", test))]
mod attempt_limit;
#[cfg(any(target_arch = "wasm32", test))]
mod config;
#[cfg(any(target_arch = "wasm32", test))]
mod persistence;
#[cfg(any(target_arch = "wasm32", test))]
mod revocation;
#[cfg(any(target_arch = "wasm32", test))]
mod runtime;
#[cfg(any(target_arch = "wasm32", test))]
mod turn_budget;
#[cfg(any(target_arch = "wasm32", test))]
mod turn_credentials;

#[cfg(target_arch = "wasm32")]
mod platform;
#[cfg(target_arch = "wasm32")]
pub use platform::{AccessObject, ShareRelayObject};

#[cfg(test)]
#[path = "runtime_tests.rs"]
mod tests;
