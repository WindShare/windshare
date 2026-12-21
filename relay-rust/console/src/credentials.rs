use crate::{MAX_ACTIVE_CREDENTIALS, credential_view, http::ConsoleError, text_id};
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use serde_json::{Value, json};
use windshare_relay_access::{Credential, CredentialLimit, CredentialState};

pub const CREDENTIAL_HISTORY_PAGE_SIZE: usize = 50;

// Leave room for personal devices and service key rotation on small self-hosted nodes.
const OWNER_RESERVED_CREDENTIALS: usize = 10;
pub const MAX_ACCOUNT_CREDENTIALS: usize = MAX_ACTIVE_CREDENTIALS - OWNER_RESERVED_CREDENTIALS;

impl From<CredentialLimit> for ConsoleError {
    fn from(limit: CredentialLimit) -> Self {
        let code = match limit {
            CredentialLimit::Account => "account_credential_capacity",
            CredentialLimit::Node => "credential_capacity",
        };
        Self::too_many_requests(code, 0)
    }
}

/// A service key has its own principal but still belongs to the owner's issuance budget.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct CredentialUsage {
    pub owner_issued: usize,
    pub account_bound: usize,
}

impl CredentialUsage {
    pub fn view(self) -> Value {
        json!({"issued": self.issued(), "account_bound": self.account_bound})
    }

    pub const fn issued(self) -> usize {
        self.owner_issued.saturating_add(self.account_bound)
    }

    /// # Errors
    /// All new credentials, including owner-issued keys, must fit the node limit.
    pub const fn require_node_slot(self) -> Result<(), CredentialLimit> {
        if self.issued() >= MAX_ACTIVE_CREDENTIALS {
            return Err(CredentialLimit::Node);
        }
        Ok(())
    }

    /// # Errors
    /// Rejects account devices at either the account ceiling or the node limit.
    pub const fn require_account_slot(self) -> Result<(), CredentialLimit> {
        // When both limits apply, only revoking an account credential helps this caller.
        if self.account_bound >= MAX_ACCOUNT_CREDENTIALS {
            return Err(CredentialLimit::Account);
        }
        self.require_node_slot()
    }
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct RevokedCredentialPosition {
    revoked_at: u64,
    credential_id: [u8; 16],
}

impl RevokedCredentialPosition {
    const fn from_credential(credential: &Credential) -> Option<Self> {
        let CredentialState::Revoked { at } = credential.state else {
            return None;
        };
        Some(Self {
            revoked_at: at,
            credential_id: credential.id,
        })
    }

    pub fn parse(value: &str) -> Option<Self> {
        let (time, id) = value.split_once('.')?;
        let revoked_at = u64::try_from(time.parse::<i64>().ok()?).ok()?;
        if id.len() != 22 {
            return None;
        }
        let credential_id = URL_SAFE_NO_PAD.decode(id).ok()?.try_into().ok()?;
        Some(Self {
            revoked_at,
            credential_id,
        })
    }

    pub const fn revoked_at(&self) -> u64 {
        self.revoked_at
    }

    pub const fn credential_id(&self) -> [u8; 16] {
        self.credential_id
    }

    fn cursor(&self) -> String {
        format!("{}.{}", self.revoked_at, text_id(&self.credential_id))
    }
}

pub fn credential_history(mut credentials: Vec<Credential>) -> Value {
    let has_more = credentials.len() > CREDENTIAL_HISTORY_PAGE_SIZE;
    credentials.truncate(CREDENTIAL_HISTORY_PAGE_SIZE);
    let next = credentials
        .last()
        .filter(|_| has_more)
        .and_then(RevokedCredentialPosition::from_credential)
        .map(|position| position.cursor());
    let credentials: Vec<_> = credentials.iter().map(credential_view).collect();
    json!({"credentials": credentials, "next_cursor": next})
}
