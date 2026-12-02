use crate::{Connection, Controller, request::Command};
use serde::{Deserialize, Serialize};

#[cfg(test)]
#[path = "supershare_tests.rs"]
pub mod tests;

#[derive(Clone, Copy, Debug, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum SuperSharePlan {
    Month,
    LongTerm,
}

#[derive(Clone, Copy, Debug, Deserialize, PartialEq, Eq)]
#[serde(tag = "state", rename_all = "snake_case")]
pub enum RedemptionStatus {
    Running,
    Succeeded {
        plan: SuperSharePlan,
    },
    Invalid,
    RateLimited {
        #[serde(default)]
        retry_after_seconds: u32,
    },
    Unavailable,
}

#[derive(Clone, Debug, Deserialize, PartialEq, Eq)]
pub struct SuperShareRedemption {
    pub operation_id: String,
    #[serde(flatten)]
    pub status: RedemptionStatus,
}

#[derive(Serialize)]
pub struct SuperShareInput {
    pub(crate) code: String,
    pub(crate) idempotency_key: String,
}

#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct SuperShareRequest(Option<SuperShareRedemption>);

impl SuperShareRequest {
    pub fn result(&self, operation_id: &str) -> Option<RedemptionStatus> {
        self.0
            .as_ref()
            .filter(|r| r.operation_id == operation_id && r.status != RedemptionStatus::Running)
            .map(|r| r.status)
    }

    pub(crate) fn pending_id(&self) -> Option<&str> {
        self.0
            .as_ref()
            .filter(|r| r.status == RedemptionStatus::Running)
            .map(|r| r.operation_id.as_str())
    }

    pub(crate) fn reconcile(&mut self, receipt: Option<SuperShareRedemption>) {
        if let Some(receipt) = receipt
            && self.pending_id() == Some(receipt.operation_id.as_str())
        {
            self.0 = Some(receipt);
        }
    }

    pub(crate) fn fail(&mut self, id: &str) {
        if self.pending_id() == Some(id) {
            self.close();
        }
    }

    pub(crate) fn close(&mut self) {
        if let Some(receipt) = &mut self.0
            && receipt.status == RedemptionStatus::Running
        {
            receipt.status = RedemptionStatus::Unavailable;
        }
    }
}

impl Controller {
    pub fn redeem_supershare_code(&self, code: String, idempotency_key: String) -> Option<String> {
        let mut submitted_id = None;
        self.shared.update(|draft| {
            let model = draft.read();
            if let Some(pending_operation_id) = model.supershare_request.pending_id() {
                tracing::debug!(
                    event = "desktop.supershare_redeem_ignored",
                    session_id = ?model.session_id,
                    pending_operation_id,
                    reason = "already_pending",
                );
                return;
            }
            let closed_reason = match model.connection {
                Connection::Closing => Some("connection_closing"),
                Connection::Closed(_) => Some("connection_closed"),
                Connection::Starting | Connection::Connected | Connection::Reconnecting(_) => None,
            };
            if let Some(reason) = closed_reason {
                tracing::warn!(
                    event = "desktop.supershare_redeem_queue_failed",
                    session_id = ?model.session_id,
                    reason,
                );
                return;
            }
            // Allocate under the model lock so concurrent callers enqueue strictly
            // increasing IDs, matching the host's monotonic watermark check.
            let id = self.operation_id("supershare");
            let command = Command::RedeemSupershareCode {
                operation_id: id.clone(),
                supershare: SuperShareInput {
                    code,
                    idempotency_key,
                },
            };
            match self.enqueue_command(command) {
                Ok(()) => {
                    draft.write().supershare_request =
                        SuperShareRequest(Some(SuperShareRedemption {
                            operation_id: id.clone(),
                            status: RedemptionStatus::Running,
                        }));
                    submitted_id = Some(id);
                }
                Err(error) => {
                    tracing::warn!(
                        event = "desktop.supershare_redeem_queue_failed",
                        session_id = ?model.session_id,
                        operation_id = %id,
                        reason = error.reason(),
                    );
                }
            }
        });
        if submitted_id.is_some() {
            let _ = self.shared.wake.notify();
        }
        submitted_id
    }
}
