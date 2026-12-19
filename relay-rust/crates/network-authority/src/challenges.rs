mod email;
pub mod work;

pub use email::EmailDelivery;
pub use email::{AcceptedEmail, EmailCheck, EmailOwner, EmailRecipient};

use crate::{Fault, registration::digest};
use anyhow::{Result, ensure};
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};

pub const REGISTRATION_EMAIL_PREFIX: &str = "registration-email-proof";
pub const CHALLENGE_SECONDS: u64 = 15 * 60;
const MAX_SOLUTION_BYTES: usize = 128;
const MAX_CHALLENGE_ID_BYTES: usize = 64;

#[derive(Clone, Copy)]
pub struct Answer<'a> {
    pub id: &'a str,
    pub solution: &'a str,
}

impl<'a> Answer<'a> {
    pub(crate) fn parse(id: Option<&'a str>, solution: Option<&'a str>) -> Result<Option<Self>> {
        let (Some(id), Some(solution)) = (id, solution) else {
            return Ok(None);
        };
        ensure!(
            id.len() <= MAX_CHALLENGE_ID_BYTES && solution.len() <= MAX_SOLUTION_BYTES,
            Fault::Invalid
        );
        Ok(Some(Self { id, solution }))
    }
}

pub fn fingerprint(id: &str) -> String {
    // Verification tokens must never appear in diagnostics.
    URL_SAFE_NO_PAD.encode(digest(id))
}
