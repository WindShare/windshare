use alloc::string::String;
use serde::{Deserialize, Serialize};
use sha2::{Digest as _, Sha256};

use crate::Attribution;

#[derive(Clone, Copy, Debug, Eq, PartialEq, Serialize, Deserialize)]
pub struct Digest(pub [u8; 32]);

impl Digest {
    pub fn of(secret: &[u8]) -> Self {
        Self(Sha256::digest(secret).into())
    }
}

#[derive(Clone, Copy, Debug, Eq, PartialEq, Serialize, Deserialize)]
pub enum CredentialState {
    Active,
    Revoked { at: u64 },
}

#[derive(Clone, Debug, Eq, PartialEq, Serialize, Deserialize)]
pub struct Credential {
    pub principal: [u8; 16],
    pub id: [u8; 16],
    pub name: String,
    pub digest: Digest,
    pub created_at: u64,
    pub last_used_at: Option<u64>,
    pub state: CredentialState,
}

/// Issuance source is independent of the principal's traffic priority.
#[derive(Clone, Copy, Debug, Eq, PartialEq, Serialize)]
#[serde(rename_all = "snake_case")]
pub enum CredentialSource {
    Account,
    Owner,
    Configuration,
}

pub struct InventoryCredential {
    pub credential: Credential,
    pub source: CredentialSource,
}

impl InventoryCredential {
    pub const fn owner_issued(credential: Credential) -> Self {
        Self {
            credential,
            source: CredentialSource::Owner,
        }
    }
}

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum Refusal {
    AccessDenied,
    Expired,
    Pending,
    SlowDown { retry_after_ms: u64 },
    Cancelled,
    AlreadyCompleted,
    InvalidName,
}

impl Credential {
    pub fn active_attribution(&self) -> Option<Attribution> {
        (self.state == CredentialState::Active).then_some(Attribution::Credential {
            principal: self.principal,
            credential: self.id,
        })
    }

    /// Admission is checked for each fresh registration, never cached on a socket.
    ///
    /// # Errors
    /// A revoked or mismatched credential cannot mint a new grant.
    pub fn authorize(&mut self, digest: Digest, now: u64) -> Result<Attribution, Refusal> {
        if self.digest != digest {
            return Err(Refusal::AccessDenied);
        }
        let attribution = self.active_attribution().ok_or(Refusal::AccessDenied)?;
        self.last_used_at = Some(now);
        Ok(attribution)
    }

    pub fn revoke(&mut self, now: u64) {
        if self.state == CredentialState::Active {
            self.state = CredentialState::Revoked { at: now };
        }
    }
}
