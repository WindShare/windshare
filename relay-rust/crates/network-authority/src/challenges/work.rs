use super::{Answer, CHALLENGE_SECONDS};
use crate::{Challenge, PepperRing, RegistrationMode, registration::RegistrationAttempt};
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use sha2::{Digest, Sha256};
use subtle::ConstantTimeEq;
use windshare_relay_access::source::hmac_sha256;

const DOMAIN: &[u8] = b"windshare/authority-registration-work/v2\0";
// One difficulty byte and seven bytes of Unix seconds preserve both the 192-bit
// tag and the 32-byte ID used in the client's work loop.
const HEADER_BYTES: usize = size_of::<u64>();
const TAG_BYTES: usize = 24;
const TOKEN_BYTES: usize = HEADER_BYTES + TAG_BYTES;

#[derive(Clone, Copy)]
pub struct Terms {
    pub bits: u8,
    pub expires_at: u64,
}

impl Terms {
    pub const fn live(self, now: u64) -> bool {
        self.expires_at > now && self.expires_at - now <= CHALLENGE_SECONDS
    }

    fn header(self) -> [u8; HEADER_BYTES] {
        let mut header = self.expires_at.to_be_bytes();
        assert_eq!(header[0], 0, "Unix seconds must fit the work token");
        header[0] = self.bits;
        header
    }

    const fn from_header(mut header: [u8; HEADER_BYTES]) -> Self {
        let bits = header[0];
        header[0] = 0;
        Self {
            bits,
            expires_at: u64::from_be_bytes(header),
        }
    }

    pub fn issue(self, peppers: &PepperRing, attempt: RegistrationAttempt) -> Challenge {
        let header = self.header();
        let tag = authentication_tag(peppers.active_key(), attempt, header);
        let mut token = [0_u8; TOKEN_BYTES];
        token[..HEADER_BYTES].copy_from_slice(&header);
        token[HEADER_BYTES..].copy_from_slice(&tag);
        Challenge {
            id: URL_SAFE_NO_PAD.encode(token),
            delivery_revision: None,
            mode: RegistrationMode::ProofOfWork,
            bits: self.bits,
            expires_at: self.expires_at,
        }
    }
}

fn authentication_tag(
    key: &[u8],
    attempt: RegistrationAttempt,
    header: [u8; HEADER_BYTES],
) -> [u8; TAG_BYTES] {
    let mac = hmac_sha256(key, &[DOMAIN, attempt.digest(), &header]);
    *mac.first_chunk().expect("tag fits SHA-256")
}

#[derive(Debug)]
pub enum Rejection {
    InvalidToken,
    Expired,
    DifficultyRaised,
    IncorrectSolution,
}

pub fn verify(
    peppers: &PepperRing,
    attempt: RegistrationAttempt,
    minimum_bits: u8,
    now: u64,
    answer: Answer<'_>,
) -> Result<Terms, Rejection> {
    let mut token = [0_u8; TOKEN_BYTES];
    if URL_SAFE_NO_PAD.decode_slice(answer.id, &mut token) != Ok(TOKEN_BYTES) {
        return Err(Rejection::InvalidToken);
    }
    let (header, tag) = token
        .split_first_chunk::<HEADER_BYTES>()
        .expect("fixed-length token");
    if !peppers
        .any_key_matches(|key| bool::from(authentication_tag(key, attempt, *header).ct_eq(tag)))
    {
        return Err(Rejection::InvalidToken);
    }
    let issued = Terms::from_header(*header);
    if !issued.live(now) {
        return Err(Rejection::Expired);
    }
    // A lower minimum must not strand completed work. The client still owes
    // the difficulty it was issued, even if a new offer would be cheaper.
    if issued.bits < minimum_bits {
        return Err(Rejection::DifficultyRaised);
    }
    if !matches_difficulty(answer, issued.bits) {
        return Err(Rejection::IncorrectSolution);
    }
    Ok(issued)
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
