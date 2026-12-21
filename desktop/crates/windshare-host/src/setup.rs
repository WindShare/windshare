use serde::Deserialize;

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
        #[serde(flatten)]
        context: SetupContext,
        #[serde(default)]
        revocation_pending: bool,
    },
    Failed {
        #[serde(flatten)]
        context: SetupContext,
        recovery: Option<SetupRecovery>,
        #[serde(default)]
        suggest_access_key: bool,
        error: crate::Failure,
    },
    Cancelling {
        #[serde(flatten)]
        context: SetupContext,
    },
    Cancelled {
        #[serde(flatten)]
        context: SetupContext,
    },
    CancelFailed {
        #[serde(flatten)]
        context: SetupContext,
        error: crate::Failure,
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

#[derive(Clone, Copy, Debug, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum ApprovalSource {
    New,
    Resumed,
}

#[derive(Clone, Debug, Deserialize, PartialEq, Eq)]
pub struct DeviceApproval {
    pub source: ApprovalSource,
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
    #[serde(default)]
    pub relay_removed: bool,
    #[serde(default)]
    pub isolated_records: usize,
}

#[derive(Clone, Copy, Debug, Deserialize, serde::Serialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum RelayOperation {
    #[serde(rename = "add")]
    AddProfile,
    AuthorizeDevice,
}

#[derive(Clone, Copy, Debug, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum SetupRecovery {
    Unknown,
    Restart,
    Continue,
    Cancel,
    RetryCancel,
    Revoke,
    Blocked,
    Replace,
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
            Self::CancelFailed { .. } => "cancel_failed",
        }
    }

    pub const fn context(&self) -> Option<&SetupContext> {
        match self {
            Self::Idle => None,
            Self::Running { context, .. }
            | Self::Finished { context, .. }
            | Self::Failed { context, .. }
            | Self::Cancelling { context }
            | Self::Cancelled { context }
            | Self::CancelFailed { context, .. } => Some(context),
        }
    }

    pub const fn busy(&self) -> bool {
        matches!(self, Self::Running { .. } | Self::Cancelling { .. })
    }

    /// True while a setup or cancellation is running or failed to cancel and
    /// therefore still locks configuration and blocks quiet shutdown.
    pub const fn has_active_work(&self) -> bool {
        self.busy()
            || matches!(
                self,
                Self::CancelFailed { .. }
                    | Self::Failed {
                        recovery: Some(SetupRecovery::RetryCancel),
                        ..
                    }
            )
    }

    /// True when a pairing is paused on disk without locking other relays or
    /// requiring quit confirmation.
    pub const fn is_paused_pairing(&self) -> bool {
        matches!(
            self,
            Self::Failed {
                recovery: Some(SetupRecovery::Continue | SetupRecovery::Cancel),
                ..
            }
        )
    }

    /// True once the setup has reached a terminal outcome that neither locks
    /// configuration nor remains paused as an active pairing.
    pub const fn is_settled(&self) -> bool {
        match self {
            Self::Finished { .. } | Self::Cancelled { .. } => true,
            Self::Failed { .. } => !self.has_active_work() && !self.is_paused_pairing(),
            Self::Idle
            | Self::Running { .. }
            | Self::Cancelling { .. }
            | Self::CancelFailed { .. } => false,
        }
    }

    pub const fn can_retry_revocation(&self) -> bool {
        matches!(
            self,
            Self::Failed {
                recovery: Some(SetupRecovery::Revoke),
                ..
            }
        )
    }

    pub const fn resumable_pairing(&self) -> Option<&SetupContext> {
        if let Self::Failed {
            context,
            recovery: Some(SetupRecovery::Continue),
            ..
        } = self
        {
            Some(context)
        } else {
            None
        }
    }

    /// True when a failed setup can be superseded in place by submitting an
    /// access key against the shown pairing receipt.
    pub const fn replaceable_pairing(&self) -> Option<&SetupContext> {
        if let Self::Failed {
            context,
            recovery: Some(SetupRecovery::Continue | SetupRecovery::Replace),
            ..
        } = self
        {
            Some(context)
        } else {
            None
        }
    }

    // A paused pairing can still be retried or cancelled without reserving
    // the session for its original share or preventing edits to other relays.
    pub const fn can_configure(&self) -> bool {
        !self.has_active_work()
    }

    /// The owning share and the global settings dialog can handle the setup
    /// inline. Other shares only need to return to it while configuration is locked.
    pub fn configuration_blocker_for(&self, operation_id: &str) -> Option<&SetupContext> {
        self.context().filter(|context| {
            !self.can_configure()
                && !operation_id.is_empty()
                && context.operation_id != operation_id
        })
    }

    pub const fn requires_cancellation(&self) -> bool {
        matches!(
            self,
            Self::Cancelling { .. }
                | Self::CancelFailed { .. }
                | Self::Failed {
                    recovery: Some(SetupRecovery::Cancel | SetupRecovery::RetryCancel),
                    ..
                }
        )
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
            at_capacity: false,
        }
    }
}

const fn enabled_by_default() -> bool {
    true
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
            Self::Frontend(_) => "frontend",
        }
    }
}
