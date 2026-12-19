use super::{Answer, CHALLENGE_SECONDS};
use crate::{Challenge, PepperRing, RegistrationMode, registration::RegistrationAttempt};
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use sha2::{Digest, Sha256};
use subtle::ConstantTimeEq;
use windshare_relay_access::source::hmac_sha256;

const DOMAIN: &[u8] = b"windshare/authority-registration-work/v1\0";
const EXPIRY_BYTES: usize = size_of::<u64>();
// A 192-bit authentication tag leaves room for expiry in the original 32-byte
// ID. A longer base64 ID would push ordinary client inputs into a second SHA block.
const TAG_BYTES: usize = 24;
const TOKEN_BYTES: usize = EXPIRY_BYTES + TAG_BYTES;

fn authentication_tag(
    key: &[u8],
    attempt: RegistrationAttempt,
    bits: u8,
    expiry: [u8; EXPIRY_BYTES],
) -> [u8; TAG_BYTES] {
    let mac = hmac_sha256(key, &[DOMAIN, attempt.digest(), &[bits], &expiry]);
    *mac.first_chunk().expect("tag fits SHA-256")
}

// Keep the ID opaque to the existing clients. The registration attempt and current
// difficulty are already known to the verifier, so neither needs to travel in the ID.
pub fn issue(
    peppers: &PepperRing,
    attempt: RegistrationAttempt,
    bits: u8,
    expires_at: u64,
) -> Challenge {
    let expiry = expires_at.to_be_bytes();
    let tag = authentication_tag(peppers.active_key(), attempt, bits, expiry);
    let mut token = [0_u8; TOKEN_BYTES];
    token[..EXPIRY_BYTES].copy_from_slice(&expiry);
    token[EXPIRY_BYTES..].copy_from_slice(&tag);
    Challenge {
        id: URL_SAFE_NO_PAD.encode(token),
        delivery_revision: None,
        mode: RegistrationMode::ProofOfWork,
        bits,
        expires_at,
    }
}

pub fn accepts(
    peppers: &PepperRing,
    attempt: RegistrationAttempt,
    bits: u8,
    now: u64,
    answer: Answer<'_>,
) -> bool {
    let mut token = [0_u8; TOKEN_BYTES];
    if URL_SAFE_NO_PAD.decode_slice(answer.id, &mut token) != Ok(TOKEN_BYTES) {
        return false;
    }
    let (expiry, tag) = token
        .split_first_chunk::<EXPIRY_BYTES>()
        .expect("fixed-length token");
    let expires_at = u64::from_be_bytes(*expiry);
    if expires_at <= now || expires_at - now > CHALLENGE_SECONDS {
        return false;
    }
    // Bind to the durable registration identity, not the IP. Moving networks
    // must preserve completed work, and issuance is idempotent for that identity.
    peppers.any_key_matches(|key| {
        bool::from(authentication_tag(key, attempt, bits, *expiry).ct_eq(tag))
    }) && matches_difficulty(answer, bits)
}

fn matches_difficulty(answer: Answer<'_>, bits: u8) -> bool {
    let hash = Sha256::new()
        .chain_update(answer.id.as_bytes())
        .chain_update(answer.solution.as_bytes())
        .finalize();
    let bytes = hash.iter().take_while(|byte| **byte == 0).count();
    let zeroes = bytes * 8
        + hash
            .get(bytes)
            .map_or(0, |byte| byte.leading_zeros() as usize);
    zeroes >= usize::from(bits)
}
