mod channel;
#[cfg(any(windows, target_os = "linux", target_os = "macos", test))]
mod delivery;
#[cfg(any(windows, target_os = "linux", target_os = "macos", test))]
pub use delivery::{DeliveryError, MissingReceipt};
mod file_url;
#[cfg(any(windows, target_os = "linux"))]
mod handoff;
mod intent;
pub mod launch;
#[cfg(target_os = "linux")]
pub mod linux;
pub mod macos;
mod platform;
pub mod protocol;
#[cfg(any(windows, target_os = "linux", target_os = "macos", test))]
mod server;
#[cfg(any(windows, target_os = "linux", target_os = "macos", test))]
mod transport;
#[cfg(any(target_os = "linux", target_os = "macos"))]
mod unix;
#[cfg(windows)]
pub mod windows;

pub use channel::InstallChannel;
pub use intent::{
    EntrySource, IntentId, IntentValidationError, MAX_SELECTED_ROOTS, SelectionError, ShareIntent,
};
pub use macos::ConfigRequirement;
pub use platform::{
    DispatchHandoff, InstanceOwner, OwnerLaunch, Scope, Server, deliver, receive_dispatch,
    show_failure_before_exit, startup_activation_token,
};
#[cfg(feature = "window")]
pub use platform::{PresentAction, PresentTrigger, present_window};
pub use protocol::{
    Activation, ActivationToken, DispatchAck, DispatchEnvelope, ForegroundPresentation, Phase,
    Reply, Request,
};

#[cfg(test)]
#[path = "intent_tests.rs"]
mod tests;
