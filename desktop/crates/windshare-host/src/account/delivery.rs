use super::{AccountCommand, AccountStatus};
use serde::Deserialize;
use std::num::NonZeroU64;

#[derive(Clone, Debug, Deserialize, PartialEq, Eq)]
pub struct PendingEmail {
    pub address: String,
    pub challenge: EmailChallenge,
}

#[derive(Clone, Debug, Deserialize, PartialEq, Eq)]
pub struct EmailChallenge {
    pub id: String,
}

// Profile verification follows the account across device changes. A resend
// creates a different challenge even when the address stays the same.
#[derive(Debug, PartialEq, Eq)]
pub enum EmailCodeDelivery {
    Registration(NonZeroU64),
    Profile {
        account_id: String,
        challenge: String,
    },
}

impl EmailCodeDelivery {
    pub fn registration(status: &AccountStatus) -> Option<Self> {
        if !status.signed_out() {
            return None;
        }
        NonZeroU64::new(status.registration_code_revision).map(Self::Registration)
    }

    pub fn profile(status: &AccountStatus, account_id: &str) -> Option<Self> {
        if status.selected()?.account != account_id {
            return None;
        }
        Some(Self::Profile {
            account_id: account_id.to_owned(),
            challenge: status.pending_email.as_ref()?.challenge.id.clone(),
        })
    }

    pub fn command(&self, code: String) -> AccountCommand {
        match self {
            Self::Registration(delivery_revision) => AccountCommand::Verify {
                delivery_revision: *delivery_revision,
                code,
            },
            Self::Profile {
                account_id,
                challenge,
            } => AccountCommand::ConfirmProfileEmail {
                account_id: account_id.clone(),
                challenge: challenge.clone(),
                code,
            },
        }
    }
}

#[cfg(test)]
#[path = "delivery_tests.rs"]
mod tests;
