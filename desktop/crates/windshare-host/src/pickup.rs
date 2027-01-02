use crate::{Controller, request::Command};
use serde::{Deserialize, Serialize};

#[derive(Clone, Copy, Debug, Deserialize, Serialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum PickupMode {
    Single,
    Reusable,
}

#[derive(Clone, Copy, Debug, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum PickupProblem {
    Busy,
    Denied,
    Unsupported,
    Unavailable,
}

#[derive(Clone, Copy, Debug, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum Delivery {
    Confirmed,
    Unconfirmed,
}

#[derive(Clone, Copy, Debug, Deserialize, PartialEq, Eq)]
#[serde(tag = "phase", rename_all = "snake_case")]
pub enum PickupPhase {
    Registering,
    Active {
        expires_at_ms: Option<i64>,
        idle_expires_at_ms: Option<i64>,
    },
    Consumed,
    Confirmed,
    Unconfirmed,
    Exhausted,
    Expired,
    Closed,
    RegistrationFailed {
        problem: PickupProblem,
    },
    LeaseLost,
}

#[derive(Clone, Copy, Debug, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum RepeatAccess {
    Account,
    Deployment,
}

#[derive(Clone, Debug, Deserialize, PartialEq, Eq)]
pub struct Pickup {
    pub generation: u64,
    pub mode: PickupMode,
    pub page_url: String,
    pub repeat_access: RepeatAccess,
    #[serde(default)]
    pub suspended: bool,
    pub confirmed: u64,
    pub last_delivery: Option<Delivery>,
    pub last_delivery_at_ms: Option<i64>,
    #[serde(flatten)]
    pub phase: PickupPhase,
}

impl Pickup {
    pub const fn running(&self) -> bool {
        matches!(
            self.phase,
            PickupPhase::Registering | PickupPhase::Active { .. } | PickupPhase::Consumed
        )
    }

    pub fn readable(&self, now_ms: i64) -> bool {
        !self.suspended
            && matches!(self.phase, PickupPhase::Active { expires_at_ms, .. }
            if expires_at_ms.is_none_or(|deadline| deadline > now_ms))
    }
}

#[derive(Clone, Copy, Serialize)]
#[serde(tag = "action", rename_all = "snake_case")]
pub enum PickupAction {
    Open { generation: u64, mode: PickupMode },
    Read { generation: u64 },
    Close { generation: u64 },
}

impl PickupAction {
    pub(crate) const fn name(self) -> &'static str {
        match self {
            Self::Open { .. } => "open",
            Self::Read { .. } => "read",
            Self::Close { .. } => "close",
        }
    }
}

// Deliberately neither Debug nor Clone. A credential only travels from an
// acknowledged private request to its panel, never through Model or feedback.
pub struct PickupCode(String);

impl PickupCode {
    pub fn digits(&self) -> &str {
        &self.0
    }

    pub fn grouped(&self) -> String {
        let code = self.digits();
        format!("{} {} {}", &code[..3], &code[3..6], &code[6..])
    }
}

pub enum PickupReply {
    Accepted,
    Code(PickupCode),
    Failed(PickupProblem),
}

impl PickupReply {
    pub(crate) fn from_host(
        action: PickupAction,
        code: Option<String>,
        error: Option<&crate::Failure>,
    ) -> Self {
        if let Some(error) = error {
            return Self::Failed(if error.code == "pickup_unsupported" {
                PickupProblem::Unsupported
            } else {
                PickupProblem::Unavailable
            });
        }
        if matches!(action, PickupAction::Read { .. }) {
            return match code {
                Some(digits) if digits.len() == 9 && digits.bytes().all(|b| b.is_ascii_digit()) => {
                    Self::Code(PickupCode(digits))
                }
                _ => Self::Failed(PickupProblem::Unavailable),
            };
        }
        Self::Accepted
    }
}

impl Controller {
    pub fn pickup(
        &self,
        operation_id: &str,
        task_id: &str,
        pickup: PickupAction,
    ) -> async_channel::Receiver<PickupReply> {
        let (reply, result) = async_channel::bounded(1);
        let command = Command::Pickup {
            operation_id: operation_id.into(),
            task_id: task_id.into(),
            pickup,
            reply,
        };
        match self.enqueue_command(command) {
            Ok(()) => {
                let _ = self.shared.wake.notify();
            }
            Err(error) => tracing::warn!(
                event = "desktop.pickup_enqueue_failed",
                operation_id,
                task_id,
                action = pickup.name(),
                reason = error.reason(),
            ),
        }
        result
    }
}
