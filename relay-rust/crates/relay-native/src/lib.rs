//! Native HTTP/WebSocket lifecycle host with bounded connection I/O.

mod actor;
mod build_info;
mod config;
mod connection;
mod console;
mod discovery;
mod environment;
mod generation;
mod http;
pub mod node;
mod pairing;
mod registry;
mod socket;
mod storage;
pub mod stun;

pub use build_info::{build_info, version_line};
pub use config::Endpoint;
pub use connection::ConnectionLimits;
pub use http::{OriginPolicy, SourcePolicy};
pub use registry::{Server, ServerSetup};
pub use storage::Database;

#[cfg(test)]
#[path = "fixtures_tests.rs"]
mod test_support;
