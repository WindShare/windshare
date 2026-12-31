//! Service identity and enrollment policy. Hosts own storage, entropy, clocks and admin authentication.
#![no_std]
extern crate alloc;

mod attribution;
pub mod blocks;
pub mod build;
pub mod bursts;
mod cbor;
mod credential;
pub mod descriptor;
pub mod device_login;
pub mod endpoint;
pub mod entitlement;
pub mod governor;
mod json_content_type;
pub mod revocations;
pub mod source;
pub mod ticket;
pub mod trust;
pub mod usage;
pub use attribution::{AccountId, Attribution, CredentialId, Issuer, Principal};
mod enrollment;

pub use credential::{Credential, CredentialSource, CredentialState, Digest, Refusal};
pub use enrollment::{
    CredentialLimit, ENROLLMENT_LIFETIME_MS, Enrollment, EnrollmentState, POLL_INTERVAL_MS, Poll,
    validate_name,
};
pub use json_content_type::is_json_content_type;

pub const PRIVATE_PRINCIPAL: &str = "owner";
pub const ANONYMOUS_PRINCIPAL: &str = "anonymous";
