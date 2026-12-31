//! Account and traffic policy stays synchronous and independent of the Worker host.
mod account_admin;
mod accounts;
mod administrator;
mod admission;
mod block_store;
mod challenges;
pub mod community;
#[cfg(any(test, target_arch = "wasm32"))]
mod device_login;
pub(crate) mod endpoints;
pub mod fleet;
mod governance;
mod model;
#[cfg(any(test, target_arch = "wasm32"))]
mod monitoring;
mod nodes;
mod password;
mod profile;
mod registration;
mod revocation_store;
mod signing;
#[cfg(any(test, target_arch = "wasm32"))]
mod source;
mod store;
mod usage;
pub use account_admin::{AccountDetails, AccountPage, AccountSummary, DailyUsage};
pub use admission::WorkIssuance;
use anyhow::Result;
pub use challenges::EmailDelivery;
#[cfg(any(test, target_arch = "wasm32"))]
pub use device_login::DeviceApproval;
pub use governance::{
    Block, MilestoneReview, PolicySnapshot,
    public_mail::{
        ConfigurationFault, MailDisabled, MailFailure, MailFailureReason, MailReadiness,
        PublicDelivery,
    },
};
pub use model::*;
pub use nodes::{
    ConnectionRefusals, IntervalReport, LoadInterval, Node, NodeDetails, NodeHeartbeat,
    NodeLoadReport, NodePage, NodePolicyChange, RelaySample, Zone,
};
pub use password::{PASSWORD_SALT_BYTES, PasswordVerifier, PepperRing, StoredPassword};
pub use profile::{EmailVerification, Mailbox};
pub use signing::Signing;
pub use store::{Environment, Store};
pub use usage::UsageOutcome;

use registration::delivery::RegistrationSends;

pub struct Authority<R, E> {
    registration_sends: RegistrationSends,
    pub store: R,
    pub environment: E,
    pub signing: Signing,
}
impl<R: Store, E: Environment> Authority<R, E> {
    /// # Errors
    /// Configuration cannot move the certified signing generation backwards.
    pub fn new(store: R, environment: E, signing: Signing) -> Result<Self> {
        Self::with_sends(store, environment, signing, RegistrationSends::default())
    }

    fn with_sends(
        mut store: R,
        environment: E,
        signing: Signing,
        registration_sends: RegistrationSends,
    ) -> Result<Self> {
        signing.activate(&mut store, environment.now())?;
        Ok(Self {
            registration_sends,
            store,
            environment,
            signing,
        })
    }
    /// # Errors
    /// Propagates malformed or unreadable persisted configuration.
    pub fn settings(&self) -> Result<Settings> {
        Ok(store::load(&self.store, "settings")?.unwrap_or_default())
    }
}
#[cfg(target_arch = "wasm32")]
mod host;
#[cfg(target_arch = "wasm32")]
pub use host::NetworkAuthority;
#[cfg(all(test, not(target_arch = "wasm32")))]
#[path = "host/fleet/reconcile.rs"]
mod directory_reconcile;
#[cfg(all(test, not(target_arch = "wasm32")))]
#[path = "host/fleet/observation.rs"]
mod fleet_observation;
#[cfg(all(test, not(target_arch = "wasm32")))]
#[path = "host/fleet/route.rs"]
mod fleet_route;
#[cfg(all(test, not(target_arch = "wasm32")))]
#[path = "host/media_type.rs"]
mod media_type;
#[cfg(all(test, not(target_arch = "wasm32")))]
#[path = "host/fleet/public_directory.rs"]
mod public_directory;
#[cfg(all(test, not(target_arch = "wasm32")))]
#[path = "host/telemetry.rs"]
mod telemetry;
#[cfg(test)]
#[path = "authority_tests.rs"]
mod tests;
