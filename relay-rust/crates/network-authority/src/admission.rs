mod issuance;
mod login;
mod password_change;
pub use issuance::WorkIssuance;
pub use login::LoginTarget;

use crate::{
    Authority, Challenge, Environment, Fault, Mailbox, Rate, Registration, RegistrationMode,
    Settings, Store,
    challenges::{AcceptedEmail, Answer, CHALLENGE_SECONDS, EmailCheck, fingerprint, work},
    registration::RegistrationAttempt,
    store::{key, load, save},
};
use anyhow::Result;
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use serde::{Deserialize, Serialize};
use windshare_relay_access::{
    AccountId,
    entitlement::DAY_SECONDS,
    source::{daily_bucket_digest, hmac_sha256},
};

const SOURCE_BURSTS_FOR_WORK: u64 = 2;
const GLOBAL_REGISTRATION_KEY: &str = "creation-global";
const SOURCE_BUCKET_DOMAIN: &[u8] = b"windshare/authority-source-bucket/v1";
const SOURCE_LOG_DOMAIN: &[u8] = b"windshare/authority-source-log/v1";
const THROTTLE_BUCKET_DOMAIN: &[u8] = b"windshare/authority-throttle-bucket/v1";
const RECIPIENT_BUCKET_DOMAIN: &[u8] = b"windshare/authority-recipient-bucket/v1";
const SOURCE_LOG_DIGEST_BYTES: usize = 16;

#[derive(Clone, Copy)]
pub enum ThrottleTarget<'a> {
    /// Caller IP or `/64` source: rotates daily with the active pepper for IPv4 privacy.
    Source(&'a str),
    /// Aliases of one mailbox share a delivery budget. The pepper protects unregistered
    /// addresses without resetting the recipient cooldown at midnight.
    Recipient(&'a Mailbox),
    /// Internal random 128-bit account ID: stable across day rollover and pepper rotation.
    Account(&'a AccountId),
    /// Singleton global budget: stable across day rollover and pepper rotation.
    Global,
}

enum Authorization {
    Automatic,
    Work,
    Email(AcceptedEmail),
}

#[derive(Clone, Copy, Serialize, Deserialize)]
struct TokenBucket {
    credit: u64,
    updated: u64,
    #[serde(default)]
    expires_at: u64,
}

impl TokenBucket {
    const fn new(rate: &Rate, now: u64) -> Self {
        Self {
            credit: rate.burst,
            updated: now,
            expires_at: now,
        }
    }

    fn load(store: &impl Store, key: &str, rate: &Rate, now: u64) -> Result<Self> {
        Ok(Self::restore(load(store, key)?, rate, now))
    }

    const fn restore(previous: Option<Self>, rate: &Rate, now: u64) -> Self {
        let Some(mut bucket) = previous else {
            return Self::new(rate, now);
        };
        bucket.refill(rate, now);
        bucket
    }

    const fn refill(&mut self, rate: &Rate, now: u64) {
        let elapsed = now.saturating_sub(self.updated);
        let refill = elapsed / rate.refill_seconds;
        let credit = self.credit.saturating_add(refill);
        // Pruning may already have removed an expired row, even if the rate changed.
        // A full bucket cannot bank time toward another credit.
        if self.expires_at <= now || credit >= rate.burst {
            *self = Self::new(rate, now);
        } else if refill > 0 {
            self.credit = credit;
            self.updated = now - elapsed % rate.refill_seconds;
        }
    }

    const fn spend(&mut self, rate: &Rate) {
        debug_assert!(
            self.credit > 0,
            "CheckedBudget must guarantee available credit"
        );
        self.credit = self.credit.saturating_sub(1);
        self.mark_expiry(rate);
    }

    const fn mark_expiry(&mut self, rate: &Rate) {
        let missing = rate.burst.saturating_sub(self.credit);
        self.expires_at = self
            .updated
            .saturating_add(missing.saturating_mul(rate.refill_seconds));
    }

    const fn retry_after(&self, rate: &Rate, now: u64) -> u64 {
        if self.credit == 0 {
            rate.refill_seconds
                .saturating_sub(now.saturating_sub(self.updated))
        } else {
            0
        }
    }
}

/// Verified rate-limit reservation ready to spend inside the same synchronous transaction.
/// Can only be constructed after admission succeeds so empty buckets cannot be spent.
#[must_use = "spend the reserved budget or drop it explicitly on a non-charging outcome"]
struct CheckedBudget {
    key: String,
    bucket: TokenBucket,
    rate: Rate,
}

fn admit(scope: &str, retry_after: u64) -> Result<()> {
    if retry_after > 0 {
        tracing::debug!(event = "authority_throttled", scope, retry_after);
        return Err(Fault::RateLimited { retry_after }.into());
    }
    Ok(())
}

#[derive(Serialize, Deserialize)]
struct SourceRegistrations {
    #[serde(flatten)]
    bucket: TokenBucket,
    bursts: u64,
}

pub struct RegistrationAdmission {
    source_key: String,
    source_bucket: String,
    source: SourceRegistrations,
    source_rate: Rate,
    global: TokenBucket,
    global_rate: Rate,
    now: u64,
    authorization: Authorization,
}

impl RegistrationAdmission {
    pub(crate) const fn mode(&self) -> RegistrationMode {
        match self.authorization {
            Authorization::Automatic => RegistrationMode::Automatic,
            Authorization::Work => RegistrationMode::ProofOfWork,
            Authorization::Email(_) => RegistrationMode::Email,
        }
    }

    pub(crate) fn source_bucket(&self) -> &str {
        &self.source_bucket
    }

    pub(crate) const fn verified_email(&self) -> Option<&Mailbox> {
        match &self.authorization {
            Authorization::Email(email) => Some(email.mailbox()),
            Authorization::Automatic | Authorization::Work => None,
        }
    }

    pub(crate) fn consume(mut self, store: &mut impl Store) -> Result<Option<Mailbox>> {
        // Registration on a fresh device spends one slot even if its mailbox
        // recovers an existing account. A retry of an issued device never gets here.
        self.source.bucket.spend(&self.source_rate);
        self.global.spend(&self.global_rate);
        store.prune_rate_limits(self.now)?;
        save(store, &self.source_key, &self.source)?;
        save(store, GLOBAL_REGISTRATION_KEY, &self.global)?;
        match self.authorization {
            Authorization::Email(email) => email.consume(store).map(Some),
            Authorization::Automatic | Authorization::Work => Ok(None),
        }
    }
}

struct RegistrationContext<'a> {
    attempt: RegistrationAttempt,
    source_id: &'a [u8; 32],
    source_bucket: &'a str,
    mode: RegistrationMode,
    escalated: bool,
    global_credit: u64,
    now: u64,
}

impl RegistrationContext<'_> {
    fn changed(&self) -> anyhow::Error {
        tracing::debug!(event = "registration_answer_obsolete",
            attempt = %self.attempt.fingerprint(), source_bucket = self.source_bucket, required = ?self.mode);
        Fault::RegistrationChanged.into()
    }
}

impl<R: Store, E: Environment> Authority<R, E> {
    fn daily_digest(&self, domain: &[u8], identity: &[u8], now: u64) -> [u8; 32] {
        // Key source buckets and logs with the active PASSWORD_PEPPER plus the UTC day
        // epoch so stored keys and logs resist IPv4 inversion without requiring a new secret.
        daily_bucket_digest(
            self.environment.password_peppers().active_key(),
            domain,
            now / DAY_SECONDS,
            identity,
        )
    }

    fn throttle_key(&self, scope: &str, target: ThrottleTarget<'_>, now: u64) -> String {
        // Keep all throttle records under `throttle/*` so `prune_rate_limits` reclaims
        // refilled rows while confining daily privacy rotation to source identifiers.
        match target {
            ThrottleTarget::Source(source) => key(
                &format!("throttle/{scope}"),
                &self.daily_digest(THROTTLE_BUCKET_DOMAIN, source.as_bytes(), now),
            ),
            ThrottleTarget::Recipient(mailbox) => key(
                &format!("throttle/{scope}"),
                &hmac_sha256(
                    self.environment.password_peppers().active_key(),
                    &[
                        RECIPIENT_BUCKET_DOMAIN,
                        b"\0",
                        mailbox.canonical().as_bytes(),
                    ],
                ),
            ),
            ThrottleTarget::Account(account) => key(&format!("throttle/{scope}"), account),
            ThrottleTarget::Global => format!("throttle/{scope}/global"),
        }
    }

    fn source_log_tag(&self, source: &str, now: u64) -> String {
        let digest = self.daily_digest(SOURCE_LOG_DOMAIN, source.as_bytes(), now);
        URL_SAFE_NO_PAD.encode(&digest[..SOURCE_LOG_DIGEST_BYTES])
    }

    fn load_bucket(
        &self,
        scope: &str,
        target: ThrottleTarget<'_>,
        rate: &Rate,
        now: u64,
    ) -> Result<(String, TokenBucket)> {
        let key = self.throttle_key(scope, target, now);
        let bucket = TokenBucket::load(&self.store, &key, rate, now)?;
        Ok((key, bucket))
    }

    fn spend_budgets(
        &mut self,
        now: u64,
        budgets: impl IntoIterator<Item = CheckedBudget>,
    ) -> Result<()> {
        self.store.prune_rate_limits(now)?;
        for mut budget in budgets {
            budget.bucket.spend(&budget.rate);
            save(&mut self.store, &budget.key, &budget.bucket)?;
        }
        Ok(())
    }

    fn checked_source(
        &self,
        scope: &str,
        source: &str,
        rate: Rate,
        now: u64,
    ) -> Result<CheckedBudget> {
        let (key, bucket) = self.load_bucket(scope, ThrottleTarget::Source(source), &rate, now)?;
        let retry_after = bucket.retry_after(&rate, now);
        tracing::trace!(
            event = "authority_source_admission",
            scope,
            source_bucket = %self.source_log_tag(source, now),
            retry_after,
        );
        admit(scope, retry_after)?;
        Ok(CheckedBudget { key, bucket, rate })
    }

    pub(crate) fn check_throttle(
        &self,
        scope: &str,
        target: ThrottleTarget<'_>,
        rate: &Rate,
    ) -> Result<()> {
        let now = self.environment.now();
        let (_, bucket) = self.load_bucket(scope, target, rate, now)?;
        admit(scope, bucket.retry_after(rate, now))
    }

    fn checked_budgets<const N: usize>(
        &self,
        now: u64,
        limits: [(&str, ThrottleTarget<'_>, Rate); N],
    ) -> Result<Vec<CheckedBudget>> {
        let mut loaded = Vec::with_capacity(N);
        let mut blocker = ("", 0);
        for (scope, target, rate) in limits {
            let (key, bucket) = self.load_bucket(scope, target, &rate, now)?;
            let retry_after = bucket.retry_after(&rate, now);
            if retry_after > blocker.1 {
                blocker = (scope, retry_after);
            }
            loaded.push((key, bucket, rate));
        }
        admit(blocker.0, blocker.1)?;
        Ok(loaded
            .into_iter()
            .map(|(key, bucket, rate)| CheckedBudget { key, bucket, rate })
            .collect())
    }

    fn throttle_all_at<const N: usize>(
        &mut self,
        now: u64,
        limits: [(&str, ThrottleTarget<'_>, Rate); N],
    ) -> Result<()> {
        // Global backpressure must leave an innocent caller's local budget intact.
        let budgets = self.checked_budgets(now, limits)?;
        self.spend_budgets(now, budgets)
    }

    pub(crate) fn throttle_all<const N: usize>(
        &mut self,
        limits: [(&str, ThrottleTarget<'_>, Rate); N],
    ) -> Result<()> {
        self.throttle_all_at(self.environment.now(), limits)
    }

    // A request started before delivery cannot know its revision. Resolve that
    // race in the same transaction as issuance, even for an already solved PoW.
    fn protect_registration_email(&self, ctx: &RegistrationContext<'_>) -> Result<()> {
        if let Some(challenge) = self.live_registration_email(ctx.attempt, ctx.now)? {
            return Err(verification_required(ctx, challenge));
        }
        if self.registration_sends.contains(ctx.attempt) {
            tracing::debug!(event = "registration_email_in_flight",
                attempt = %ctx.attempt.fingerprint(), source_bucket = ctx.source_bucket);
            return Err(Fault::RegistrationSending.into());
        }
        Ok(())
    }

    fn authorize_registration(
        &mut self,
        ctx: &RegistrationContext<'_>,
        request: &Registration,
        settings: &Settings,
        issuance: &mut WorkIssuance,
    ) -> Result<Authorization> {
        if let Registration::Verify {
            challenge,
            solution,
            ..
        } = request
        {
            let answer = Answer::new(challenge, solution)?;
            if answer.is_registration_email() {
                // A delivered code still identifies its mailbox after a policy change.
                match self.check_registration_email(ctx.attempt, answer)? {
                    EmailCheck::Accepted(email) => return Ok(Authorization::Email(email)),
                    EmailCheck::Retry(challenge) => {
                        return Err(verification_required(ctx, challenge));
                    }
                    EmailCheck::Unavailable if ctx.mode != RegistrationMode::Email => {
                        return Err(ctx.changed());
                    }
                    EmailCheck::Unavailable => {}
                }
            } else if ctx.mode != RegistrationMode::Email {
                self.protect_registration_email(ctx)?;
                let checked = work::verify(
                    self.environment.password_peppers(),
                    ctx.attempt,
                    ctx.now,
                    answer,
                );
                tracing::debug!(
                    event = "registration_work_checked",
                    attempt = %ctx.attempt.fingerprint(),
                    source_bucket = ctx.source_bucket,
                    challenge_fingerprint = %fingerprint(answer.id),
                    configured_bits = settings.pow_bits,
                    issued_bits = checked.as_ref().ok().map(|terms| terms.bits),
                    rejection = ?checked.as_ref().err(),
                    accepted = checked.is_ok(),
                );
                if checked.is_ok() {
                    return Ok(Authorization::Work);
                }
                // A stale answer is never consent to automatic registration.
                if ctx.mode == RegistrationMode::Automatic {
                    return Err(ctx.changed());
                }
            }
        } else {
            self.protect_registration_email(ctx)?;
        }
        let challenge = match ctx.mode {
            RegistrationMode::Automatic if matches!(request, Registration::Inspect { .. }) => {
                return Err(Fault::RegistrationAvailable.into());
            }
            RegistrationMode::Automatic => return Ok(Authorization::Automatic),
            RegistrationMode::ProofOfWork => {
                issuance.challenge(ctx, settings, self.environment.password_peppers())?
            }
            RegistrationMode::Email => {
                if self.registration_sender()?.is_none() {
                    tracing::debug!(event = "registration_mail_not_ready",
                        attempt = %ctx.attempt.fingerprint(), source_bucket = ctx.source_bucket);
                    return Err(Fault::RegistrationUnavailable.into());
                }
                Challenge {
                    id: String::new(),
                    delivery_revision: None,
                    mode: ctx.mode,
                    bits: 0,
                    expires_at: ctx.now + CHALLENGE_SECONDS,
                }
            }
        };
        Err(verification_required(ctx, challenge))
    }

    pub(crate) fn admit_registration(
        &mut self,
        source: &str,
        attempt: RegistrationAttempt,
        request: &Registration,
        settings: &Settings,
        account_count: u64,
        issuance: &mut WorkIssuance,
    ) -> Result<RegistrationAdmission> {
        let now = self.environment.now();
        let source_id = self.daily_digest(SOURCE_BUCKET_DOMAIN, source.as_bytes(), now);
        let source_key = key("creation-source", &source_id);
        let source_bucket = self.source_log_tag(source, now);
        let mut local =
            load::<SourceRegistrations>(&self.store, &source_key)?.unwrap_or_else(|| {
                SourceRegistrations {
                    bucket: TokenBucket::new(&settings.source_rate, now),
                    bursts: 0,
                }
            });
        let global = TokenBucket::load(
            &self.store,
            GLOBAL_REGISTRATION_KEY,
            &settings.global_rate,
            now,
        )?;
        local.bucket.refill(&settings.source_rate, now);
        if local.bucket.credit == settings.source_rate.burst {
            local.bursts = 0;
        }
        let policy_mode = settings.registration.mode(account_count);
        let local_wait = local.bucket.retry_after(&settings.source_rate, now);
        let global_wait = global.retry_after(&settings.global_rate, now);
        let retry_after = local_wait.max(global_wait);
        if retry_after > 0 {
            let reason = registration_rate_reason(local_wait > 0, global_wait > 0);
            // Only automatic registration can escalate. Once it has escalated,
            // repeated refusals cannot affect admission and must stay read-only.
            if local_wait > 0
                && policy_mode == RegistrationMode::Automatic
                && local.bursts < SOURCE_BURSTS_FOR_WORK
            {
                local.bursts += 1;
                local.bucket.mark_expiry(&settings.source_rate);
                self.store.prune_rate_limits(now)?;
                save(&mut self.store, &source_key, &local)?;
            }
            tracing::debug!(
                event = "registration_rate_limited",
                attempt = %attempt.fingerprint(),
                source_bucket = %source_bucket,
                reason,
                bursts = local.bursts,
                retry_after,
            );
            return Err(Fault::RateLimited { retry_after }.into());
        }
        let escalated =
            policy_mode == RegistrationMode::Automatic && local.bursts >= SOURCE_BURSTS_FOR_WORK;
        let mode = if escalated {
            RegistrationMode::ProofOfWork
        } else {
            policy_mode
        };
        let ctx = RegistrationContext {
            attempt,
            source_id: &source_id,
            source_bucket: &source_bucket,
            mode,
            escalated,
            global_credit: global.credit,
            now,
        };
        let authorization = self.authorize_registration(&ctx, request, settings, issuance)?;
        let admission = RegistrationAdmission {
            source_key,
            source_bucket,
            source: local,
            source_rate: settings.source_rate.clone(),
            global,
            global_rate: settings.global_rate.clone(),
            now,
            authorization,
        };
        if admission.mode() != mode {
            tracing::info!(event = "registration_proof_honored",
                attempt = %attempt.fingerprint(), source_bucket = admission.source_bucket(),
                required = ?mode, verified = ?admission.mode());
        }
        Ok(admission)
    }
}

const fn registration_rate_reason(local_empty: bool, global_empty: bool) -> &'static str {
    match (local_empty, global_empty) {
        (true, true) => "source_and_global_rate_limited",
        (true, false) => "source_rate_limited",
        (false, _) => "global_rate_limited",
    }
}

fn verification_required(ctx: &RegistrationContext<'_>, challenge: Challenge) -> anyhow::Error {
    tracing::debug!(
        event = "registration_verification_required",
        attempt = %ctx.attempt.fingerprint(),
        source_bucket = ctx.source_bucket,
        mode = ?challenge.mode,
        required = ?ctx.mode,
        reason = if challenge.delivery_revision.is_some() { "email_retry" }
            else if ctx.escalated { "source_burst" } else { "policy" },
    );
    Fault::Verification { challenge }.into()
}
