use crate::{Connection, Controller, request::Command};
use serde::{Deserialize, Serialize};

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
    code: String,
    idempotency_key: String,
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

    fn pending_id(&self) -> Option<&str> {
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
        let id = self.operation_id("supershare");
        let mut submitted = false;
        self.shared.update(|draft| {
            if draft.read().supershare_request.pending_id().is_some()
                || matches!(
                    draft.read().connection,
                    Connection::Closing | Connection::Closed(_)
                )
            {
                return;
            }
            let command = Command::RedeemSupershareCode {
                operation_id: id.clone(),
                supershare: SuperShareInput {
                    code,
                    idempotency_key,
                },
            };
            if self.enqueue(command).is_ok() {
                draft.write().supershare_request = SuperShareRequest(Some(SuperShareRedemption {
                    operation_id: id.clone(),
                    status: RedemptionStatus::Running,
                }));
                submitted = true;
            }
        });
        if submitted {
            self.shared.notify();
        }
        submitted.then_some(id)
    }
}
