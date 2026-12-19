use super::{
    Answer, CHALLENGE_SECONDS, MAX_SOLUTION_BYTES, REGISTRATION_EMAIL_PREFIX, fingerprint,
};
use crate::{
    Authority, Challenge, Environment, Fault, Mailbox, Rate, RegistrationMode, Store,
    admission::ThrottleTarget,
    registration::{RegistrationAttempt, digest},
    store::{key, load, save},
};
use anyhow::{Result, anyhow};
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use serde::{Deserialize, Serialize};
use windshare_relay_access::AccountId;

const MAX_ATTEMPTS: u8 = 5;
const DELIVERY_REVISION_KEY: &str = "email-delivery-revision";
const EMAIL_CODE_MODULUS: u128 = 1_000_000;
const EMAIL_SOURCE_RATE: Rate = Rate {
    burst: 3,
    refill_seconds: 60,
};
const EMAIL_RECIPIENT_RATE: Rate = Rate {
    burst: 3,
    refill_seconds: 600,
};
const EMAIL_ACCOUNT_RATE: Rate = Rate {
    burst: 3,
    refill_seconds: 300,
};
const EMAIL_GLOBAL_RATE: Rate = Rate {
    burst: 60,
    refill_seconds: 10,
};

pub enum EmailOwner {
    Registration(RegistrationAttempt),
    Account(AccountId),
}

impl EmailOwner {
    fn key(&self) -> String {
        match self {
            Self::Registration(attempt) => key(REGISTRATION_EMAIL_PREFIX, attempt.digest()),
            Self::Account(id) => account_email_key(id),
        }
    }

    const fn binding(&self) -> &'static str {
        match self {
            Self::Registration(_) => "registration",
            Self::Account(_) => "account",
        }
    }
}

fn account_email_key(id: &AccountId) -> String {
    key("account-email-proof", id)
}

#[derive(Serialize, Deserialize)]
pub struct EmailRecipient {
    pub address: String,
    pub canonical: String,
}

#[derive(Serialize, Deserialize)]
struct EmailProof {
    id: String,
    delivery_revision: u64,
    expires_at: u64,
    attempts: u8,
    mailbox: EmailRecipient,
    code_digest: [u8; 32],
}

impl EmailProof {
    const fn live(&self, now: u64) -> bool {
        self.expires_at > now && self.attempts < MAX_ATTEMPTS
    }

    fn into_challenge(self) -> Challenge {
        Challenge {
            id: self.id,
            delivery_revision: Some(self.delivery_revision),
            mode: RegistrationMode::Email,
            bits: 0,
            expires_at: self.expires_at,
        }
    }
}

pub enum EmailCheck {
    Accepted(AcceptedEmail),
    Retry(Challenge),
    Unavailable,
}

pub struct AcceptedEmail {
    storage_key: String,
    proof: EmailProof,
}

impl AcceptedEmail {
    pub(crate) const fn mailbox(&self) -> (&str, &str) {
        let mailbox = &self.proof.mailbox;
        (mailbox.address.as_str(), mailbox.canonical.as_str())
    }

    pub(crate) fn consume(self, store: &mut impl Store) -> Result<EmailRecipient> {
        store.delete(&self.storage_key)?;
        tracing::debug!(
            event = "verification_proof_redeemed",
            challenge_fingerprint = %fingerprint(&self.proof.id),
            mode = ?RegistrationMode::Email
        );
        Ok(self.proof.mailbox)
    }
}

pub struct EmailDelivery {
    owner: EmailOwner,
    id: String,
    expires_at: u64,
    mailbox: EmailRecipient,
    code: String,
}

impl EmailDelivery {
    pub fn code(&self) -> &str {
        &self.code
    }

    pub fn challenge_fingerprint(&self) -> String {
        fingerprint(&self.id)
    }

    /// Commit after provider acceptance so a failed resend leaves the previous code usable.
    ///
    /// # Errors
    /// Propagates errors while pruning expired proofs or saving the delivered proof.
    pub fn accepted(self, store: &mut impl Store, now: u64) -> Result<Challenge> {
        if matches!(self.owner, EmailOwner::Registration(_)) {
            store.prune_registration_emails(now)?;
        }
        // Provider calls can finish out of order. Allocate in the same transaction
        // as the replacement, using one counter that survives redemption and pruning
        // without retaining a row for every abandoned registration.
        let revision = load::<u64>(store, DELIVERY_REVISION_KEY)?
            .unwrap_or_default()
            .checked_add(1)
            .ok_or_else(|| anyhow!("email delivery revision exhausted"))?;
        save(store, DELIVERY_REVISION_KEY, &revision)?;
        let proof = EmailProof {
            id: self.id,
            expires_at: self.expires_at,
            delivery_revision: revision,
            attempts: 0,
            mailbox: self.mailbox,
            code_digest: digest(&self.code),
        };
        save(store, &self.owner.key(), &proof)?;
        tracing::info!(
            event = "email_verification_delivered",
            delivery_revision = revision,
            binding = self.owner.binding(),
            challenge_fingerprint = %fingerprint(&proof.id),
        );
        Ok(proof.into_challenge())
    }
}

impl<R: Store, E: Environment> Authority<R, E> {
    pub(crate) fn issue_email_code(
        &mut self,
        source: &str,
        owner: EmailOwner,
        address: &Mailbox,
    ) -> Result<EmailDelivery> {
        let source_limit = (
            "email-source",
            ThrottleTarget::Source(source),
            EMAIL_SOURCE_RATE,
        );
        let recipient_limit = (
            "email-recipient",
            ThrottleTarget::Recipient(address.canonical()),
            EMAIL_RECIPIENT_RATE,
        );
        let global_limit = ("email-global", ThrottleTarget::Global, EMAIL_GLOBAL_RATE);
        match &owner {
            EmailOwner::Registration(_) => {
                self.throttle_all([source_limit, recipient_limit, global_limit])?;
            }
            EmailOwner::Account(id) => {
                let account_limit = (
                    "email-account",
                    ThrottleTarget::Account(id),
                    EMAIL_ACCOUNT_RATE,
                );
                self.throttle_all([source_limit, recipient_limit, account_limit, global_limit])?;
            }
        }
        // A 6-digit OTP is easy to type across devices and stays safe under the
        // 5-attempt, 15-minute challenge ceiling; reducing 128 random bits keeps
        // modulo bias below 3e-33 without retrying the RNG.
        let code = format!(
            "{:06}",
            u128::from_be_bytes(self.environment.random::<16>()?) % EMAIL_CODE_MODULUS
        );
        let delivery = EmailDelivery {
            owner,
            id: URL_SAFE_NO_PAD.encode(self.environment.random::<32>()?),
            expires_at: self.environment.now() + CHALLENGE_SECONDS,
            mailbox: EmailRecipient {
                address: address.as_str().into(),
                canonical: address.canonical().into(),
            },
            code,
        };
        tracing::info!(
            event = "email_verification_requested",
            binding = delivery.owner.binding(),
            challenge_fingerprint = %delivery.challenge_fingerprint(),
        );
        Ok(delivery)
    }

    pub(crate) fn check_registration_email(
        &mut self,
        attempt: RegistrationAttempt,
        answer: Option<Answer<'_>>,
    ) -> Result<EmailCheck> {
        let Some(answer) = answer else {
            return Ok(EmailCheck::Unavailable);
        };
        self.check_proof(
            EmailOwner::Registration(attempt).key(),
            answer.solution,
            |proof| proof.id == answer.id,
        )
    }

    pub(crate) fn verify_mailbox(
        &mut self,
        account: AccountId,
        address: &str,
        id: &str,
        code: &str,
    ) -> Result<()> {
        let checked = self.check_proof(account_email_key(&account), code, |proof| {
            proof.id == id && proof.mailbox.address == address
        })?;
        let proof = match checked {
            EmailCheck::Accepted(proof) => proof,
            EmailCheck::Retry(_) => return Err(Fault::EmailCodeIncorrect.into()),
            EmailCheck::Unavailable => return Err(Fault::EmailCodeRejected.into()),
        };
        proof.consume(&mut self.store)?;
        Ok(())
    }

    fn check_proof(
        &mut self,
        storage_key: String,
        solution: &str,
        matches: impl FnOnce(&EmailProof) -> bool,
    ) -> Result<EmailCheck> {
        let Some(mut proof) = load::<EmailProof>(&self.store, &storage_key)? else {
            return Ok(EmailCheck::Unavailable);
        };
        let now = self.environment.now();
        if !matches(&proof) || !proof.live(now) {
            return Ok(EmailCheck::Unavailable);
        }
        if solution.len() > MAX_SOLUTION_BYTES || digest(solution.trim()) != proof.code_digest {
            proof.attempts += 1;
            tracing::info!(
                event = "verification_proof_rejected",
                challenge_fingerprint = %fingerprint(&proof.id),
                mode = ?RegistrationMode::Email,
                attempts = proof.attempts
            );
            save(&mut self.store, &storage_key, &proof)?;
            // The rejected attempt counts before the proof can be offered for another try.
            return Ok(if proof.live(now) {
                EmailCheck::Retry(proof.into_challenge())
            } else {
                EmailCheck::Unavailable
            });
        }
        Ok(EmailCheck::Accepted(AcceptedEmail { storage_key, proof }))
    }
}
