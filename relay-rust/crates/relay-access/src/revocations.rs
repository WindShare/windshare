use crate::{CredentialId, Issuer, usage::STATUS_BATCH_ENTRIES};
use alloc::vec::Vec;
use serde::{Deserialize, Serialize};

pub const PAGE_ENTRIES: usize = 1024;
pub const REVOCATIONS_REQUEST_DOMAIN: &[u8] = b"windshare/node-revocations/v1\0";
pub const REVOCATIONS_RESPONSE_DOMAIN: &[u8] = b"windshare/revocations/v1\0";

#[derive(Clone, Copy, Debug, Eq, PartialEq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct RevokedCredential {
    pub seq: u64,
    pub credential: CredentialId,
    pub expires_at: u64,
}

#[derive(Clone, Debug, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct RevocationRequest {
    pub id: [u8; 16],
    pub node: [u8; 32],
    pub issuer: Issuer,
    pub body: RevocationBody,
}

#[derive(Clone, Debug, Serialize, Deserialize)]
#[serde(tag = "kind", rename_all = "snake_case", deny_unknown_fields)]
pub enum RevocationBody {
    Pull { since_seq: u64 },
    Check { credentials: Vec<CredentialId> },
}

impl RevocationRequest {
    pub fn valid(&self) -> bool {
        self.id != [0; 16]
            && self.node != [0; 32]
            && self.issuer != [0; 32]
            && match &self.body {
                RevocationBody::Pull { .. } => true,
                RevocationBody::Check { credentials } => {
                    !credentials.is_empty()
                        && credentials.len() <= STATUS_BATCH_ENTRIES
                        && credentials[0] != [0; 16]
                        && credentials.windows(2).all(|pair| pair[0] < pair[1])
                }
            }
    }
}

#[derive(Debug, Eq, PartialEq, Serialize, Deserialize)]
#[serde(tag = "kind", rename_all = "snake_case", deny_unknown_fields)]
pub enum RevocationResult {
    Page {
        entries: Vec<RevokedCredential>,
        more: bool,
    },
    Gap {
        floor_seq: u64,
        head_seq: u64,
    },
    Checked {
        revoked: Vec<CredentialId>,
    },
}

#[cfg(test)]
#[path = "revocations_tests.rs"]
mod tests;
