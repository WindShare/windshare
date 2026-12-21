use crate::{CredentialId, Digest, Refusal};
use alloc::string::String;
use serde::{Deserialize, Serialize};

pub const ENROLLMENT_LIFETIME_MS: u64 = 15 * 60 * 1_000;
pub const POLL_INTERVAL_MS: u64 = 5_000;
const MAX_NAME_BYTES: usize = 128;

#[derive(Clone, Copy, Debug, Eq, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum CredentialLimit {
    Account,
    Node,
}

#[derive(Clone, Debug, Eq, PartialEq, Serialize, Deserialize)]
pub enum EnrollmentState {
    Pending {
        last_approval_limit: Option<CredentialLimit>,
    },
    Approved {
        credential: [u8; 16],
    },
    Claimed {
        credential: [u8; 16],
    },
    Installed {
        credential: [u8; 16],
    },
    Cancelled,
}

#[derive(Clone, Debug, Eq, PartialEq, Serialize, Deserialize)]
pub struct Enrollment {
    pub id: [u8; 16],
    pub user_code: String,
    pub device_name: String,
    pub claim_digest: Digest,
    pub created_at: u64,
    pub expires_at: u64,
    pub next_poll_at: u64,
    pub state: EnrollmentState,
}

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum Poll {
    Pending {
        last_approval_limit: Option<CredentialLimit>,
    },
    Approved {
        credential: [u8; 16],
    },
    Installed {
        credential: [u8; 16],
    },
}

/// Names must be short display labels without control characters.
///
/// # Errors
/// Returns [`Refusal::InvalidName`] when empty, over 128 bytes, or containing control characters.
pub fn validate_name(name: &str) -> Result<(), Refusal> {
    if name.trim().is_empty() || name.len() > MAX_NAME_BYTES || name.chars().any(char::is_control) {
        return Err(Refusal::InvalidName);
    }
    Ok(())
}

impl Enrollment {
    /// # Errors
    /// Names must be short display labels without control characters.
    pub fn new(
        id: [u8; 16],
        user_code: String,
        device_name: String,
        claim_digest: Digest,
        now: u64,
    ) -> Result<Self, Refusal> {
        validate_name(&device_name)?;
        Ok(Self {
            id,
            user_code,
            device_name,
            claim_digest,
            created_at: now,
            expires_at: now.saturating_add(ENROLLMENT_LIFETIME_MS),
            next_poll_at: now,
            state: EnrollmentState::Pending {
                last_approval_limit: None,
            },
        })
    }

    pub const fn awaiting_approval(&self) -> bool {
        matches!(self.state, EnrollmentState::Pending { .. })
    }

    /// A late refusal must never displace a successful approval or its install receipt.
    pub const fn defer_approval(&mut self, limit: CredentialLimit) {
        if let EnrollmentState::Pending {
            last_approval_limit,
        } = &mut self.state
        {
            *last_approval_limit = Some(limit);
        }
    }

    /// Retries must match the principal bound to the original credential, even after claim.
    ///
    /// # Errors
    /// Expired and cancelled codes cannot be reused for approval.
    pub fn approved_credential(&self, now: u64) -> Result<Option<CredentialId>, Refusal> {
        self.live(now)?;
        match self.state {
            EnrollmentState::Pending { .. } => Ok(None),
            EnrollmentState::Approved { credential }
            | EnrollmentState::Claimed { credential }
            | EnrollmentState::Installed { credential } => Ok(Some(credential)),
            EnrollmentState::Cancelled => Err(Refusal::Cancelled),
        }
    }

    /// # Errors
    /// Only a live, pending request can accept a new credential.
    pub fn approve_pending(&mut self, credential: CredentialId, now: u64) -> Result<(), Refusal> {
        if self.approved_credential(now)?.is_some() {
            return Err(Refusal::AlreadyCompleted);
        }
        self.state = EnrollmentState::Approved { credential };
        Ok(())
    }

    /// # Errors
    /// Only the client holding the claim secret can poll, claim or recover its result.
    pub fn poll(&mut self, claimant: Digest, now: u64) -> Result<Poll, Refusal> {
        self.authenticate(claimant)?;
        self.live(now)?;
        if now < self.next_poll_at {
            return Err(Refusal::SlowDown {
                retry_after_ms: self.next_poll_at - now,
            });
        }
        self.next_poll_at = now.saturating_add(POLL_INTERVAL_MS);
        match self.state {
            // Polling must not consume the notice. A lost response or a second client
            // resuming this pairing must still see why the last approval failed.
            EnrollmentState::Pending {
                last_approval_limit,
            } => Ok(Poll::Pending {
                last_approval_limit,
            }),
            EnrollmentState::Approved { credential } | EnrollmentState::Claimed { credential } => {
                self.state = EnrollmentState::Claimed { credential };
                Ok(Poll::Approved { credential })
            }
            EnrollmentState::Installed { credential } => Ok(Poll::Installed { credential }),
            EnrollmentState::Cancelled => Err(Refusal::Cancelled),
        }
    }

    /// # Errors
    /// Installation acknowledges only a claimed result; repeated acknowledgements are safe.
    pub fn installed(&mut self, claimant: Digest, now: u64) -> Result<(), Refusal> {
        self.authenticate(claimant)?;
        if matches!(self.state, EnrollmentState::Installed { .. }) {
            return Ok(());
        }
        self.live(now)?;
        match self.state {
            EnrollmentState::Claimed { credential } | EnrollmentState::Installed { credential } => {
                self.state = EnrollmentState::Installed { credential }
            }
            EnrollmentState::Cancelled => return Err(Refusal::Cancelled),
            EnrollmentState::Pending { .. } | EnrollmentState::Approved { .. } => {
                return Err(Refusal::Pending);
            }
        }
        Ok(())
    }

    /// Returns an installed credential that storage must revoke atomically.
    ///
    /// # Errors
    /// A different client cannot cancel this transaction.
    pub fn cancel(&mut self, claimant: Digest) -> Result<Option<[u8; 16]>, Refusal> {
        self.authenticate(claimant)?;
        // Credentials activate only at installation. The receipt confirms durable
        // delivery of the key, not a successful local configuration commit, so a
        // claimant can still abandon an installation whose last disk write failed.
        let credential = match self.state {
            EnrollmentState::Installed { credential } => Some(credential),
            _ => None,
        };
        self.state = EnrollmentState::Cancelled;
        Ok(credential)
    }

    fn authenticate(&self, claimant: Digest) -> Result<(), Refusal> {
        if self.claim_digest == claimant {
            Ok(())
        } else {
            Err(Refusal::AccessDenied)
        }
    }

    const fn live(&self, now: u64) -> Result<(), Refusal> {
        if now >= self.expires_at {
            Err(Refusal::Expired)
        } else {
            Ok(())
        }
    }
}

#[cfg(test)]
#[path = "enrollment_tests.rs"]
mod tests;
