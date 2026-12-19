use crate::{
    Authority, Challenge, Environment, Fault, Rate, Registration, RegistrationMode, Settings,
    Store,
    challenges::{AcceptedProof, Answer, CHALLENGE_SECONDS, ProofCheck, ProofKind, VerifiedEmail},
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
const WORK_ISSUANCE_HEADROOM: u64 = 4;
const GLOBAL_CREATION_KEY: &str = "creation-global";
const GLOBAL_WORK_ISSUANCE_KEY: &str = "work-issuance-global";
const SOURCE_BUCKET_DOMAIN: &[u8] = b"windshare/authority-source-bucket/v1";
const SOURCE_LOG_DOMAIN: &[u8] = b"windshare/authority-source-log/v1";
const THROTTLE_BUCKET_DOMAIN: &[u8] = b"windshare/authority-throttle-bucket/v1";
const RECIPIENT_BUCKET_DOMAIN: &[u8] = b"windshare/authority-recipient-bucket/v1";
const SOURCE_LOG_DIGEST_BYTES: usize = 16;

#[derive(Clone, Copy)]
pub enum ThrottleTarget<'a> {
    /// Caller IP or `/64` source: rotates daily with the active pepper for IPv4 privacy.
    Source(&'a str),
    /// Canonical email recipient: keyed with the active pepper without UTC day rollover
    /// so unregistered addresses resist offline inversion without resetting cooldowns at midnight.
    Recipient(&'a str),
    /// Internal random 128-bit account ID: stable across day rollover and pepper rotation.
    Account(&'a AccountId),
    /// Singleton global budget: stable across day rollover and pepper rotation.
    Global,
}

#[derive(Serialize, Deserialize)]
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
        let mut bucket = load::<Self>(store, key)?.unwrap_or_else(|| Self::new(rate, now));
        bucket.refill(rate, now);
        Ok(bucket)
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

#[derive(Serialize, Deserialize)]
struct SourceCreation {
    #[serde(flatten)]
    bucket: TokenBucket,
    bursts: u64,
}

pub struct CreationAdmission {
    source_key: String,
    source_bucket: String,
    source: SourceCreation,
    source_rate: Rate,
    global: TokenBucket,
    global_rate: Rate,
    now: u64,
    proof: Option<AcceptedProof>,
}

impl CreationAdmission {
    pub(crate) fn mode(&self) -> RegistrationMode {
        self.proof
            .as_ref()
            .map_or(RegistrationMode::Automatic, AcceptedProof::mode)
    }

    pub(crate) fn source_bucket(&self) -> &str {
        &self.source_bucket
    }

    pub(crate) const fn verified_email(&self) -> Option<(&str, &str)> {
        match &self.proof {
            Some(proof) => proof.verified_email(),
            None => None,
        }
    }

    pub(crate) fn consume(mut self, store: &mut impl Store) -> Result<Option<VerifiedEmail>> {
        self.source.bucket.credit -= 1;
        self.source.bucket.mark_expiry(&self.source_rate);
        self.global.credit -= 1;
        self.global.mark_expiry(&self.global_rate);
        store.prune_rate_limits(self.now)?;
        save(store, &self.source_key, &self.source)?;
        save(store, GLOBAL_CREATION_KEY, &self.global)?;
        self.proof
            .map(|proof| proof.consume(store))
            .transpose()
            .map(Option::flatten)
    }
}

struct CreationContext<'a> {
    attempt: RegistrationAttempt,
    source_id: &'a [u8; 32],
    source_bucket: &'a str,
    mode: RegistrationMode,
    escalated: bool,
    now: u64,
}

impl CreationContext<'_> {
    const fn eligible_proofs(&self) -> &'static [ProofKind] {
        // Match the common case in one read. A valid delivery retains its identity
        // semantics under every policy, while work never substitutes for email.
        match self.mode {
            RegistrationMode::Email => &[ProofKind::Email],
            RegistrationMode::ProofOfWork => &[ProofKind::Work, ProofKind::Email],
            RegistrationMode::Automatic => &[ProofKind::Email, ProofKind::Work],
        }
    }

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
            ThrottleTarget::Recipient(canonical) => key(
                &format!("throttle/{scope}"),
                &hmac_sha256(
                    self.environment.password_peppers().active_key(),
                    &[RECIPIENT_BUCKET_DOMAIN, b"\0", canonical.as_bytes()],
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

    pub(crate) fn check_throttle(
        &self,
        scope: &str,
        target: ThrottleTarget<'_>,
        rate: &Rate,
    ) -> Result<()> {
        let now = self.environment.now();
        let bucket_key = self.throttle_key(scope, target, now);
        let bucket = TokenBucket::load(&self.store, &bucket_key, rate, now)?;
        let retry_after = bucket.retry_after(rate, now);
        if retry_after > 0 {
            tracing::debug!(event = "authority_throttled", scope, retry_after);
            return Err(Fault::RateLimited { retry_after }.into());
        }
        Ok(())
    }

    pub(crate) fn throttle(
        &mut self,
        source: &str,
        scope: &str,
        burst: u64,
        refill_seconds: u64,
    ) -> Result<()> {
        self.throttle_all([(
            scope,
            ThrottleTarget::Source(source),
            Rate {
                burst,
                refill_seconds,
            },
        )])
    }

    pub(crate) fn throttle_all<const N: usize>(
        &mut self,
        limits: [(&str, ThrottleTarget<'_>, Rate); N],
    ) -> Result<()> {
        let now = self.environment.now();
        let mut buckets = Vec::with_capacity(N);
        let mut retry_after = 0;
        let mut blocking_scope = "";
        for (scope, target, rate) in limits {
            let bucket_key = self.throttle_key(scope, target, now);
            let bucket = TokenBucket::load(&self.store, &bucket_key, &rate, now)?;
            let wait = bucket.retry_after(&rate, now);
            if wait > retry_after {
                retry_after = wait;
                blocking_scope = scope;
            }
            buckets.push((bucket_key, bucket, rate));
        }
        if retry_after > 0 {
            tracing::debug!(
                event = "authority_throttled",
                scope = blocking_scope,
                retry_after
            );
            return Err(Fault::RateLimited { retry_after }.into());
        }
        // Source, account and global limits are independent; spend from all only
        // when every bucket admits the operation so global backpressure never
        // drains an innocent caller's local budget.
        self.store.prune_rate_limits(now)?;
        for (bucket_key, mut bucket, rate) in buckets {
            bucket.credit -= 1;
            bucket.mark_expiry(&rate);
            save(&mut self.store, &bucket_key, &bucket)?;
        }
        Ok(())
    }

    // A request started before delivery cannot know its revision. Resolve that
    // race in the same transaction as issuance, even for an already solved PoW.
    fn protect_registration_email(&self, ctx: &CreationContext<'_>) -> Result<()> {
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
        ctx: &CreationContext<'_>,
        request: &Registration,
        settings: &Settings,
    ) -> Result<Option<AcceptedProof>> {
        if let Registration::Verify {
            challenge,
            solution,
            ..
        } = request
        {
            let answer = Answer::new(challenge, solution)?;
            match self.check_registration_answer(ctx.attempt, answer, ctx.eligible_proofs())? {
                ProofCheck::Accepted(proof) => {
                    if proof.mode() == RegistrationMode::ProofOfWork {
                        self.protect_registration_email(ctx)?;
                    }
                    if proof.mode() != ctx.mode {
                        tracing::info!(event = "registration_proof_honored",
                            attempt = %ctx.attempt.fingerprint(), source_bucket = ctx.source_bucket,
                            required = ?ctx.mode, verified = ?proof.mode());
                    }
                    return Ok(Some(proof));
                }
                ProofCheck::Retry(challenge) if challenge.mode == RegistrationMode::Email => {
                    return Err(verification_required(ctx, challenge));
                }
                // An obsolete answer cannot consent to creating an unrelated account.
                // Require a fresh request before applying the relaxed policy.
                ProofCheck::Unavailable if ctx.mode != RegistrationMode::Email => {
                    return Err(ctx.changed());
                }
                ProofCheck::Retry(_) if ctx.mode == RegistrationMode::Automatic => {
                    return Err(ctx.changed());
                }
                ProofCheck::Retry(_) | ProofCheck::Unavailable => {}
            }
        } else {
            self.protect_registration_email(ctx)?;
        }
        let challenge = match ctx.mode {
            RegistrationMode::Automatic if matches!(request, Registration::Inspect { .. }) => {
                return Err(Fault::RegistrationAvailable.into());
            }
            RegistrationMode::Automatic => return Ok(None),
            RegistrationMode::ProofOfWork => {
                self.work_challenge(ctx.attempt, ctx.source_id, ctx.source_bucket, settings)?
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

    pub(crate) fn creation_admission(
        &mut self,
        source: &str,
        attempt: RegistrationAttempt,
        request: &Registration,
        settings: &Settings,
        account_count: u64,
    ) -> Result<CreationAdmission> {
        let now = self.environment.now();
        let source_id = self.daily_digest(SOURCE_BUCKET_DOMAIN, source.as_bytes(), now);
        let source_key = key("creation-source", &source_id);
        let source_bucket = self.source_log_tag(source, now);
        let mut local =
            load::<SourceCreation>(&self.store, &source_key)?.unwrap_or_else(|| SourceCreation {
                bucket: TokenBucket::new(&settings.source_rate, now),
                bursts: 0,
            });
        let global =
            TokenBucket::load(&self.store, GLOBAL_CREATION_KEY, &settings.global_rate, now)?;
        local.bucket.refill(&settings.source_rate, now);
        if local.bucket.credit == settings.source_rate.burst {
            local.bursts = 0;
        }
        let local_wait = local.bucket.retry_after(&settings.source_rate, now);
        let global_wait = global.retry_after(&settings.global_rate, now);
        let retry_after = local_wait.max(global_wait);
        if retry_after > 0 {
            let reason = creation_rate_reason(local_wait > 0, global_wait > 0);
            if local_wait > 0 {
                // Global backpressure must not push an innocent source into PoW
                // or allocate per-source storage during a network-wide spike.
                local.bursts = local.bursts.saturating_add(1);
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
        let policy_mode = settings.registration.mode(account_count);
        let escalated =
            policy_mode == RegistrationMode::Automatic && local.bursts >= SOURCE_BURSTS_FOR_WORK;
        let mode = if escalated {
            RegistrationMode::ProofOfWork
        } else {
            policy_mode
        };
        let ctx = CreationContext {
            attempt,
            source_id: &source_id,
            source_bucket: &source_bucket,
            mode,
            escalated,
            now,
        };
        let proof = self.authorize_registration(&ctx, request, settings)?;
        Ok(CreationAdmission {
            source_key,
            source_bucket,
            source: local,
            source_rate: settings.source_rate.clone(),
            global,
            global_rate: settings.global_rate.clone(),
            now,
            proof,
        })
    }

    pub(crate) fn charge_work_issuance(
        &mut self,
        source_id: &[u8; 32],
        source_bucket: &str,
        settings: &Settings,
        now: u64,
    ) -> Result<()> {
        let source_key = key("work-issuance-source", source_id);
        let source_rate = work_issuance_rate(&settings.source_rate);
        let global_rate = work_issuance_rate(&settings.global_rate);
        let mut local = TokenBucket::load(&self.store, &source_key, &source_rate, now)?;
        let mut global =
            TokenBucket::load(&self.store, GLOBAL_WORK_ISSUANCE_KEY, &global_rate, now)?;

        let source_wait = local.retry_after(&source_rate, now);
        let global_wait = global.retry_after(&global_rate, now);
        let retry_after = source_wait.max(global_wait);
        if retry_after > 0 {
            tracing::debug!(
                event = "registration_work_issuance_limited",
                source_bucket,
                source_wait,
                global_wait
            );
            return Err(Fault::RateLimited { retry_after }.into());
        }
        local.credit -= 1;
        local.mark_expiry(&source_rate);
        global.credit -= 1;
        global.mark_expiry(&global_rate);
        self.store.prune_rate_limits(now)?;
        save(&mut self.store, &source_key, &local)?;
        save(&mut self.store, GLOBAL_WORK_ISSUANCE_KEY, &global)
    }
}

const fn creation_rate_reason(local_empty: bool, global_empty: bool) -> &'static str {
    match (local_empty, global_empty) {
        (true, true) => "source_and_global_rate_limited",
        (true, false) => "source_rate_limited",
        (false, _) => "global_rate_limited",
    }
}

fn verification_required(ctx: &CreationContext<'_>, challenge: Challenge) -> anyhow::Error {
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

const fn work_issuance_rate(rate: &Rate) -> Rate {
    // Abandoned and expired challenges use issuance capacity without creating accounts.
    Rate {
        burst: rate.burst.saturating_mul(WORK_ISSUANCE_HEADROOM),
        refill_seconds: rate.refill_seconds.div_ceil(WORK_ISSUANCE_HEADROOM),
    }
}
