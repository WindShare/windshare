use serde::{Deserialize, Serialize};

#[derive(Clone, Debug, Deserialize, PartialEq, Eq)]
pub struct RelayRecovery {
    pub relays: Vec<PendingRelay>,
    #[serde(default)]
    pub damaged_records: Vec<String>,
}

#[derive(Clone, Debug, Deserialize, PartialEq, Eq)]
pub struct PendingRelay {
    pub relay_url: String,
    pub installation: Option<InstallationOffer>,
    #[serde(default)]
    pub revocations: Vec<RevocationRef>,
}

/// Opaque to the desktop. Only the engine can resolve the original grant.
#[derive(Clone, Debug, Deserialize, Serialize, PartialEq, Eq, PartialOrd, Ord)]
#[serde(transparent)]
pub struct RevocationRef(String);

#[derive(Clone, Debug, Deserialize, PartialEq, Eq)]
#[serde(tag = "options", rename_all = "snake_case")]
pub enum InstallationOffer {
    Resume { attempt: String },
    Replace { attempt: String },
    Abandon { attempt: String },
    UnverifiedMount { attempt: String },
}

impl InstallationOffer {
    pub fn attempt(&self) -> &str {
        match self {
            Self::Resume { attempt }
            | Self::Replace { attempt }
            | Self::Abandon { attempt }
            | Self::UnverifiedMount { attempt } => attempt,
        }
    }
}

impl crate::Controller {
    pub async fn relay_recovery(&self) -> Option<RelayRecovery> {
        let (reply, response) = async_channel::bounded(1);
        self.enqueue_command(crate::request::Command::RelayRecovery { reply })
            .ok()?;
        let _ = self.shared.wake.notify();
        response.recv().await.ok()
    }

    pub async fn retry_relay_revocations(&self, revocations: Vec<RevocationRef>) -> bool {
        let (reply, response) = async_channel::bounded(1);
        if self
            .enqueue_command(crate::request::Command::RetryRelayRevocations { revocations, reply })
            .is_err()
        {
            return false;
        }
        let _ = self.shared.wake.notify();
        response.recv().await.is_ok()
    }
}

#[cfg(test)]
#[path = "setup_tests.rs"]
mod tests;

#[derive(Clone, Debug, Default, Deserialize, PartialEq, Eq)]
#[serde(tag = "state", rename_all = "snake_case")]
pub enum Setup {
    #[default]
    Idle,
    Running {
        #[serde(flatten)]
        context: SetupContext,
        #[serde(default)]
        step: SetupStep,
    },
    Finished {
        #[serde(default)]
        revocation_pending: bool,
        #[serde(flatten)]
        context: SetupContext,
    },
    Failed {
        #[serde(default)]
        revocation_pending: bool,
        #[serde(flatten)]
        context: SetupContext,
        #[serde(default)]
        suggest_access_key: bool,
        interrupted_installation: Option<InstallationOffer>,
        error: crate::Failure,
    },
    Cancelling {
        #[serde(flatten)]
        context: SetupContext,
    },
    Cancelled {
        #[serde(default)]
        revocation_pending: bool,
        #[serde(flatten)]
        context: SetupContext,
    },
}

#[derive(Clone, Debug, Default, Deserialize, PartialEq, Eq)]
#[serde(tag = "kind", rename_all = "snake_case")]
pub enum SetupStep {
    #[default]
    Discovering,
    ConfirmConsole {
        prompt: Box<ConsoleConfirmation>,
    },
    Requesting,
    AwaitingApproval {
        approval: Box<DeviceApproval>,
        last_approval_limit: Option<ApprovalLimit>,
        #[serde(default)]
        retrying: bool,
    },
    Installing {
        #[serde(default)]
        retrying: bool,
    },
    Guest,
}

#[derive(Clone, Copy, Debug, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum ApprovalLimit {
    Node,
    Account,
}

#[derive(Clone, Debug, Deserialize, PartialEq, Eq)]
pub struct DeviceApproval {
    pub verification_url: String,
    pub user_code: String,
    pub service_login: Option<ServiceLogin>,
    pub guest_available: bool,
}

#[derive(Clone, Debug, Deserialize, PartialEq, Eq)]
pub struct ConsoleConfirmation {
    pub relay_base_url: String,
    pub console_origin: String,
    pub device_name: String,
}

#[derive(Clone, Debug, Deserialize, PartialEq, Eq)]
#[serde(tag = "status", rename_all = "snake_case")]
pub enum ServiceLogin {
    Checking,
    Available { url: String, host: String },
    Unavailable,
}

#[derive(Clone, Debug, Deserialize, PartialEq, Eq)]
pub struct SetupContext {
    pub id: String,
    #[serde(default)]
    pub operation_id: String,
    #[serde(default)]
    pub frontend_saved: bool,
    #[serde(default)]
    pub relay_url: String,
    pub relay_operation: Option<RelayOperation>,
    #[serde(default)]
    pub relay_saved: bool,
    pub removal: Option<RelayRemoval>,
}

#[derive(Clone, Copy, Debug, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum RelayRemoval {
    Profile,
    Selection,
}

#[derive(Clone, Copy, Debug, Deserialize, serde::Serialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum RelayOperation {
    #[serde(rename = "add")]
    AddProfile,
    AuthorizeDevice,
}

impl Setup {
    pub(crate) fn offers_guest(&self) -> bool {
        matches!(self, Self::Running {
            step: SetupStep::AwaitingApproval { approval, .. }, ..
        } if approval.guest_available && !approval.verification_url.is_empty())
    }

    pub(crate) const fn state_name(&self) -> &'static str {
        match self {
            Self::Idle => "idle",
            Self::Running { .. } => "running",
            Self::Finished { .. } => "finished",
            Self::Failed { .. } => "failed",
            Self::Cancelling { .. } => "cancelling",
            Self::Cancelled { .. } => "cancelled",
        }
    }

    pub const fn context(&self) -> Option<&SetupContext> {
        match self {
            Self::Idle => None,
            Self::Running { context, .. }
            | Self::Finished { context, .. }
            | Self::Failed { context, .. }
            | Self::Cancelling { context }
            | Self::Cancelled { context, .. } => Some(context),
        }
    }

    pub const fn busy(&self) -> bool {
        matches!(self, Self::Running { .. } | Self::Cancelling { .. })
    }
    pub const fn is_settled(&self) -> bool {
        matches!(
            self,
            Self::Finished { .. } | Self::Cancelled { .. } | Self::Failed { .. }
        )
    }

    /// The owning share and the global settings dialog can handle the setup
    /// inline. Other shares only need to return to it while configuration is locked.
    pub fn configuration_blocker_for(&self, operation_id: &str) -> Option<&SetupContext> {
        self.context().filter(|context| {
            self.busy() && !operation_id.is_empty() && context.operation_id != operation_id
        })
    }
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum SetupRequestKind {
    Configure,
    Guest,
    Cancel { acknowledged: bool },
}

#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub enum SetupRequest {
    #[default]
    Idle,
    Pending {
        id: String,
        operation_id: String,
        kind: SetupRequestKind,
    },
    /// Local enqueue failure or synchronous host command rejection that never
    /// transitioned `Model::setup` on the host.
    Rejected { id: String, error: crate::Failure },
}

/// Authoritative settlement outcome for a tracked setup ID, reconciling the
/// local command overlay (`SetupRequest`) with host `Setup` snapshots.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum SetupSettlement<'a> {
    Finished,
    Cancelled,
    Failed(&'a crate::Failure),
}

impl SetupRequest {
    pub const fn is_pending(&self) -> bool {
        matches!(self, Self::Pending { .. })
    }
}

#[derive(Clone, Debug, Deserialize, PartialEq, Eq)]
pub struct RelayPreferences {
    pub mode: RelayMode,
    #[serde(default = "enabled_by_default")]
    pub community_nodes: bool,
    #[serde(default)]
    pub community_notice: u64,
    pub frontend: String,
    #[serde(default)]
    pub custom_frontend: bool,
    pub relays: Vec<SavedRelay>,
    #[serde(default)]
    pub repairs: Vec<MountRepair>,
    pub at_capacity: bool,
}

impl Default for RelayPreferences {
    fn default() -> Self {
        Self {
            mode: RelayMode::Automatic,
            community_nodes: true,
            community_notice: 0,
            frontend: String::new(),
            custom_frontend: false,
            relays: Vec::new(),
            repairs: Vec::new(),
            at_capacity: false,
        }
    }
}

const fn enabled_by_default() -> bool {
    true
}

#[derive(Clone, Copy, Debug, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum MountRepairKind {
    Address,
    Credential,
    Selection,
}

#[derive(Clone, Debug, Deserialize, PartialEq, Eq)]
#[serde(tag = "confirmation", rename_all = "snake_case")]
pub enum MountConfirmation {
    Available { previous: String },
    IdentityConflict,
    Unavailable,
}

#[derive(Clone, Debug, Deserialize, PartialEq, Eq)]
pub struct MountRepair {
    pub reference: String,
    pub address: String,
    #[serde(flatten)]
    pub confirmation: MountConfirmation,
    pub selected: bool,
    pub kind: MountRepairKind,
}

#[derive(Clone, Debug, Deserialize, PartialEq, Eq)]
pub struct SavedRelay {
    pub url: String,
    pub enabled: bool,
    pub console_url: Option<String>,
    pub offered_frontend: Option<String>,
}

#[derive(Clone, Copy, Debug, Default, Deserialize, serde::Serialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum RelayMode {
    #[default]
    Automatic,
    Selected,
}

#[derive(Clone, serde::Serialize)]
#[serde(tag = "action", content = "value", rename_all = "snake_case")]
pub enum PreferenceEdit {
    Mode(RelayMode),
    #[serde(serialize_with = "serialize_on_off")]
    CommunityNodes(bool),
    Enable(String),
    Disable(String),
    Remove(String),
    #[serde(rename = "confirm-previous")]
    ConfirmPrevious(String),
    Frontend(String),
}

// serde's `serialize_with` contract always passes the field by reference.
#[allow(clippy::trivially_copy_pass_by_ref)]
fn serialize_on_off<S: serde::Serializer>(
    enabled: &bool,
    serializer: S,
) -> Result<S::Ok, S::Error> {
    serializer.serialize_str(if *enabled { "on" } else { "off" })
}

impl PreferenceEdit {
    pub(crate) const fn action(&self) -> &'static str {
        match self {
            Self::Mode(_) => "mode",
            Self::CommunityNodes(_) => "community_nodes",
            Self::Enable(_) => "enable",
            Self::Disable(_) => "disable",
            Self::Remove(_) => "remove",
            Self::ConfirmPrevious(_) => "confirm-previous",
            Self::Frontend(_) => "frontend",
        }
    }
}
