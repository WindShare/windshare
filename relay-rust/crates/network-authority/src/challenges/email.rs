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

// Once an email proof is consumed or pruned, its stale answers must remain
// distinguishable from rejected stateless work. Work IDs are unpadded base64url.
const REGISTRATION_EMAIL_ID_PREFIX: &str = "email.";

impl Answer<'_> {
    pub(crate) fn is_registration_email(self) -> bool {
        self.id.starts_with(REGISTRATION_EMAIL_ID_PREFIX)
    }
}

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

pub enum DeliveryTarget {
    Direct(Mailbox),
    PublicProbe {
        inbox: Mailbox,
        destination: Mailbox,
    },
}

impl DeliveryTarget {
    const fn quota_mailbox(&self) -> &Mailbox {
        match self {
            Self::Direct(inbox) | Self::PublicProbe { inbox, .. } => inbox,
        }
    }

    fn into_destination(self) -> Mailbox {
        match self {
            Self::Direct(destination) | Self::PublicProbe { destination, .. } => destination,
        }
    }
}

pub enum EmailOwner {
    Registration(crate::registration::delivery::RegistrationSend),
    Account(AccountId),
    PublicTest(u64),
}

impl EmailOwner {
    pub(crate) fn key(&self) -> String {
        match self {
            Self::Registration(send) => key(REGISTRATION_EMAIL_PREFIX, send.attempt.digest()),
            Self::PublicTest(generation) => key("public-mail-test", &generation.to_be_bytes()),
            Self::Account(id) => account_email_key(id),
        }
    }

    const fn binding(&self) -> &'static str {
        match self {
            Self::Registration(_) => "registration",
            Self::Account(_) => "account",
            Self::PublicTest(_) => "public_mail_test",
        }
    }
}

fn account_email_key(id: &AccountId) -> String {
    key("account-email-proof", id)
}

#[derive(Serialize, Deserialize)]
struct EmailProof {
    id: String,
    delivery_revision: u64,
    expires_at: u64,
    attempts: u8,
    mailbox: Mailbox,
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
    pub(crate) const fn mailbox(&self) -> &Mailbox {
        &self.proof.mailbox
    }

    pub(crate) fn consume(self, store: &mut impl Store) -> Result<Mailbox> {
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
    pub(crate) mail_generation: u64,
    id: String,
    expires_at: u64,
    mailbox: Mailbox,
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
        if matches!(self.owner, EmailOwner::PublicTest(_)) {
            // A test still in flight during a configuration failure cannot clear it.
            anyhow::ensure!(
                crate::governance::public_mail::is_current(store, self.mail_generation)?,
                Fault::EmailCodeRejected
            );
        }
        if let EmailOwner::Registration(send) = &self.owner {
            // An earlier code may have recovered this device during a resend.
            anyhow::ensure!(!send.attempt.is_issued(store)?, Fault::RegistrationIssued);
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
        target: DeliveryTarget,
        mail_generation: u64,
    ) -> Result<(String, EmailDelivery)> {
        let source_limit = (
            "email-source",
            ThrottleTarget::Source(source),
            EMAIL_SOURCE_RATE,
        );
        let recipient_limit = (
            "email-recipient",
            ThrottleTarget::Recipient(target.quota_mailbox()),
            EMAIL_RECIPIENT_RATE,
        );
        let global_limit = ("email-global", ThrottleTarget::Global, EMAIL_GLOBAL_RATE);
        match &owner {
            EmailOwner::Registration(_) | EmailOwner::PublicTest(_) => {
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
        let mut id = URL_SAFE_NO_PAD.encode(self.environment.random::<32>()?);
        if matches!(owner, EmailOwner::Registration(_)) {
            id.insert_str(0, REGISTRATION_EMAIL_ID_PREFIX);
        }
        let delivery = EmailDelivery {
            owner,
            mail_generation,
            id,
            expires_at: self.environment.now() + CHALLENGE_SECONDS,
            mailbox: target.into_destination(),
            code,
        };
        tracing::info!(
            event = "email_verification_requested",
            binding = delivery.owner.binding(),
            challenge_fingerprint = %delivery.challenge_fingerprint(),
        );
        Ok((delivery.mailbox.as_str().to_owned(), delivery))
    }

    pub(crate) fn live_registration_email(
        &self,
        attempt: RegistrationAttempt,
        now: u64,
    ) -> Result<Option<Challenge>> {
        Ok(load::<EmailProof>(
            &self.store,
            &key(REGISTRATION_EMAIL_PREFIX, attempt.digest()),
        )?
        .filter(|proof| proof.live(now))
        .map(EmailProof::into_challenge))
    }

    pub(crate) fn check_registration_email(
        &mut self,
        attempt: RegistrationAttempt,
        answer: Answer<'_>,
    ) -> Result<EmailCheck> {
        self.check_proof(
            key(REGISTRATION_EMAIL_PREFIX, attempt.digest()),
            answer.solution,
            |proof| proof.id == answer.id,
        )
    }

    pub(crate) fn verify_mailbox(
        &mut self,
        owner: &EmailOwner,
        address: &str,
        id: &str,
        code: &str,
    ) -> Result<Mailbox> {
        let checked = self.check_proof(owner.key(), code, |proof| {
            proof.id == id && proof.mailbox.as_str() == address
        })?;
        let proof = match checked {
            EmailCheck::Accepted(proof) => proof,
            EmailCheck::Retry(_) => return Err(Fault::EmailCodeIncorrect.into()),
            EmailCheck::Unavailable => return Err(Fault::EmailCodeRejected.into()),
        };
        proof.consume(&mut self.store)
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
