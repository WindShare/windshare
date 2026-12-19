use crate::{
    Authority, Challenge, Environment, Fault, Mailbox, Rate, RegistrationMode, Settings, Store,
    admission::ThrottleTarget,
    registration::{RegistrationAttempt, digest},
    store::{key, load, save},
};
use anyhow::{Result, anyhow};
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use serde::{Deserialize, Serialize};
use sha2::{Digest, Sha256};
use windshare_relay_access::AccountId;

pub const CHALLENGE_SECONDS: u64 = 15 * 60;
const MAX_ATTEMPTS: u8 = 5;
const MAX_SOLUTION_BYTES: usize = 128;
const MAX_CHALLENGE_ID_BYTES: usize = 64;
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
#[derive(Clone, Copy, PartialEq, Eq)]
pub enum ProofKind {
    Work,
    Email,
}

impl ProofKind {
    pub(crate) const fn registration_prefix(self) -> &'static str {
        match self {
            Self::Work => "registration-proof",
            Self::Email => "registration-email-proof",
        }
    }

    fn registration_key(self, attempt: RegistrationAttempt) -> String {
        key(self.registration_prefix(), attempt.digest())
    }

    const fn mode(self) -> RegistrationMode {
        match self {
            Self::Work => RegistrationMode::ProofOfWork,
            Self::Email => RegistrationMode::Email,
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
            Self::Registration(send) => ProofKind::Email.registration_key(send.attempt),
            Self::Account(id) => account_email_key(id),
            Self::PublicTest(generation) => key("public-mail-test", &generation.to_be_bytes()),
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
enum ProofMethod {
    Work {
        bits: u8,
    },
    Email {
        address: String,
        canonical: String,
        code_digest: [u8; 32],
    },
}

pub struct VerifiedEmail {
    pub address: String,
    pub canonical: String,
}

impl ProofMethod {
    const fn kind(&self) -> ProofKind {
        match self {
            Self::Work { .. } => ProofKind::Work,
            Self::Email { .. } => ProofKind::Email,
        }
    }
}

#[derive(Serialize, Deserialize)]
struct Proof {
    id: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    delivery_revision: Option<u64>,
    expires_at: u64,
    attempts: u8,
    method: ProofMethod,
}

impl Proof {
    const fn live(&self, now: u64) -> bool {
        self.expires_at > now && self.attempts < MAX_ATTEMPTS
    }

    fn into_challenge(self) -> Challenge {
        Challenge {
            id: self.id,
            delivery_revision: self.delivery_revision,
            mode: self.method.kind().mode(),
            bits: match self.method {
                ProofMethod::Work { bits } => bits,
                ProofMethod::Email { .. } => 0,
            },
            expires_at: self.expires_at,
        }
    }

    fn challenge_fingerprint(&self) -> String {
        // Hash the challenge ID before logging so verification tokens stay out of diagnostics.
        URL_SAFE_NO_PAD.encode(digest(&self.id))
    }

    fn accepts(&self, solution: &str) -> bool {
        match &self.method {
            ProofMethod::Email { code_digest, .. } => digest(solution.trim()) == *code_digest,
            ProofMethod::Work { bits } => {
                let hash = Sha256::new()
                    .chain_update(self.id.as_bytes())
                    .chain_update(solution.as_bytes())
                    .finalize();
                let bytes = hash.iter().take_while(|byte| **byte == 0).count();
                let zeroes = bytes * 8
                    + hash
                        .get(bytes)
                        .map_or(0, |byte| byte.leading_zeros() as usize);
                zeroes >= usize::from(*bits)
            }
        }
    }
}

#[derive(Clone, Copy)]
pub struct Answer<'a> {
    id: &'a str,
    solution: &'a str,
}

impl<'a> Answer<'a> {
    pub(crate) fn new(id: &'a str, solution: &'a str) -> Result<Self> {
        anyhow::ensure!(
            !id.is_empty()
                && id.len() <= MAX_CHALLENGE_ID_BYTES
                && solution.len() <= MAX_SOLUTION_BYTES,
            Fault::Invalid
        );
        Ok(Self { id, solution })
    }
}

pub enum ProofCheck {
    Accepted(AcceptedProof),
    Retry(Challenge),
    Unavailable,
}

pub struct AcceptedProof {
    storage_key: String,
    proof: Proof,
}

impl AcceptedProof {
    pub(crate) const fn mode(&self) -> RegistrationMode {
        self.proof.method.kind().mode()
    }

    pub(crate) const fn verified_email(&self) -> Option<(&str, &str)> {
        match &self.proof.method {
            ProofMethod::Work { .. } => None,
            ProofMethod::Email {
                address, canonical, ..
            } => Some((address.as_str(), canonical.as_str())),
        }
    }

    pub(crate) fn consume(self, store: &mut impl Store) -> Result<Option<VerifiedEmail>> {
        store.delete(&self.storage_key)?;
        tracing::debug!(
            event = "verification_proof_redeemed",
            challenge_fingerprint = %self.proof.challenge_fingerprint(),
            mode = ?self.proof.method.kind().mode()
        );
        Ok(match self.proof.method {
            ProofMethod::Work { .. } => None,
            ProofMethod::Email {
                address, canonical, ..
            } => Some(VerifiedEmail { address, canonical }),
        })
    }
}

pub struct EmailDelivery {
    owner: EmailOwner,
    pub(crate) mail_generation: u64,
    proof: Proof,
    code: String,
}

impl EmailDelivery {
    pub fn code(&self) -> &str {
        &self.code
    }

    pub fn challenge_fingerprint(&self) -> String {
        self.proof.challenge_fingerprint()
    }

    /// Commit after provider acceptance so a failed resend leaves the previous code usable.
    ///
    /// # Errors
    /// Propagates errors while pruning expired proofs or saving the delivered proof.
    pub fn accepted(mut self, store: &mut impl Store, now: u64) -> Result<Challenge> {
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
            store.prune_registration_proofs(ProofKind::Email, now)?;
        }
        // Provider calls can finish out of order. Allocate in the same transaction
        // as the replacement, using one counter that survives redemption and pruning
        // without retaining a row for every abandoned registration.
        let revision = load::<u64>(store, DELIVERY_REVISION_KEY)?
            .unwrap_or_default()
            .checked_add(1)
            .ok_or_else(|| anyhow!("email delivery revision exhausted"))?;
        save(store, DELIVERY_REVISION_KEY, &revision)?;
        self.proof.delivery_revision = Some(revision);
        save(store, &self.owner.key(), &self.proof)?;
        tracing::info!(
            event = "email_verification_delivered",
            delivery_revision = revision,
            binding = self.owner.binding(),
            challenge_fingerprint = %self.proof.challenge_fingerprint(),
        );
        Ok(self.proof.into_challenge())
    }
}

impl<R: Store, E: Environment> Authority<R, E> {
    fn new_proof(&mut self, method: ProofMethod) -> Result<Proof> {
        Ok(Proof {
            id: URL_SAFE_NO_PAD.encode(self.environment.random::<32>()?),
            expires_at: self.environment.now() + CHALLENGE_SECONDS,
            delivery_revision: None,
            attempts: 0,
            method,
        })
    }

    pub(crate) fn work_challenge(
        &mut self,
        attempt: RegistrationAttempt,
        source_id: &[u8; 32],
        source_bucket: &str,
        settings: &Settings,
    ) -> Result<Challenge> {
        let kind = ProofKind::Work;
        let storage_key = kind.registration_key(attempt);
        let now = self.environment.now();
        let bits = settings.pow_bits;
        if let Some(proof) = load::<Proof>(&self.store, &storage_key)?
            && matches!(proof.method, ProofMethod::Work { bits: expected } if expected == bits)
            && proof.live(now)
        {
            return Ok(proof.into_challenge());
        }
        // Retrieving the same challenge spends capacity only when it needs replacement.
        self.charge_work_issuance(source_id, source_bucket, settings, now)?;
        let proof = self.new_proof(ProofMethod::Work { bits })?;
        self.store.prune_registration_proofs(kind, now)?;
        save(&mut self.store, &storage_key, &proof)?;
        tracing::debug!(
            event = "registration_work_challenge_issued",
            challenge_fingerprint = %proof.challenge_fingerprint(),
            bits,
            expires_at = proof.expires_at
        );
        Ok(proof.into_challenge())
    }

    pub(crate) fn issue_email_code(
        &mut self,
        source: &str,
        owner: EmailOwner,
        address: &Mailbox,
        mail_generation: u64,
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
        let method = ProofMethod::Email {
            address: address.as_str().into(),
            canonical: address.canonical().into(),
            code_digest: digest(&code),
        };
        let proof = self.new_proof(method)?;
        tracing::info!(
            event = "email_verification_requested",
            binding = owner.binding(),
            challenge_fingerprint = %proof.challenge_fingerprint(),
        );
        Ok(EmailDelivery {
            owner,
            mail_generation,
            proof,
            code,
        })
    }

    pub(crate) fn live_registration_email(
        &self,
        attempt: RegistrationAttempt,
        now: u64,
    ) -> Result<Option<Challenge>> {
        Ok(
            load::<Proof>(&self.store, &ProofKind::Email.registration_key(attempt))?
                .filter(|proof| proof.live(now))
                .map(Proof::into_challenge),
        )
    }

    pub(crate) fn check_registration_answer(
        &mut self,
        attempt: RegistrationAttempt,
        answer: Answer<'_>,
        eligible: &[ProofKind],
    ) -> Result<ProofCheck> {
        // The same setup can hold a work challenge and a delivery. Only the
        // matching ID can spend an attempt, even if the policy has changed.
        for &kind in eligible {
            let checked =
                self.check_proof(kind.registration_key(attempt), answer.solution, |proof| {
                    proof.id == answer.id && proof.method.kind() == kind
                })?;
            if !matches!(checked, ProofCheck::Unavailable) {
                return Ok(checked);
            }
        }
        Ok(ProofCheck::Unavailable)
    }

    pub(crate) fn verify_mailbox(
        &mut self,
        owner: &EmailOwner,
        address: &str,
        id: &str,
        code: &str,
    ) -> Result<()> {
        let checked = self.check_proof(owner.key(), code, |proof| {
            proof.id == id && matches!(&proof.method, ProofMethod::Email { address: target, .. } if target == address)
        })?;
        let proof = match checked {
            ProofCheck::Accepted(proof) => proof,
            ProofCheck::Retry(_) => return Err(Fault::EmailCodeIncorrect.into()),
            ProofCheck::Unavailable => return Err(Fault::EmailCodeRejected.into()),
        };
        proof.consume(&mut self.store)?;
        Ok(())
    }

    fn check_proof(
        &mut self,
        storage_key: String,
        solution: &str,
        matches: impl FnOnce(&Proof) -> bool,
    ) -> Result<ProofCheck> {
        let Some(mut proof) = load::<Proof>(&self.store, &storage_key)? else {
            return Ok(ProofCheck::Unavailable);
        };
        let now = self.environment.now();
        if !matches(&proof) || !proof.live(now) {
            return Ok(ProofCheck::Unavailable);
        }
        if solution.len() > MAX_SOLUTION_BYTES || !proof.accepts(solution) {
            proof.attempts += 1;
            tracing::info!(
                event = "verification_proof_rejected",
                challenge_fingerprint = %proof.challenge_fingerprint(),
                mode = ?proof.method.kind().mode(),
                attempts = proof.attempts
            );
            save(&mut self.store, &storage_key, &proof)?;
            // The rejected attempt counts before the proof can be offered for another try.
            return Ok(if proof.live(now) {
                ProofCheck::Retry(proof.into_challenge())
            } else {
                ProofCheck::Unavailable
            });
        }
        Ok(ProofCheck::Accepted(AcceptedProof { storage_key, proof }))
    }
}
