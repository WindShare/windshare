use super::{RegistrationContext, TokenBucket};
use crate::{
    Challenge, Fault, PepperRing, Rate, Settings,
    challenges::{CHALLENGE_SECONDS, fingerprint, work},
};
use anyhow::Result;
use hashlink::LruCache;

const WORK_ISSUANCE_HEADROOM: u64 = 4;
const MIN_GLOBAL_OFFER_BURST: u64 = 2;
// Eviction bounds memory independently of the configured rates.
const TRACKED_SOURCES: usize = 8192;
const RECENT_ATTEMPTS: usize = 8192;

/// Shared by requests to a single authority instance. Eviction can cost a retry
/// its free reissue, but never invalidates a token or grants account creation.
pub struct WorkIssuance {
    global: Option<TokenBucket>,
    sources: LruCache<[u8; 32], TokenBucket>,
    retries: LruCache<[u8; 32], work::Terms>,
}

impl Default for WorkIssuance {
    fn default() -> Self {
        Self {
            global: None,
            sources: LruCache::new(TRACKED_SOURCES),
            retries: LruCache::new(RECENT_ATTEMPTS),
        }
    }
}

impl WorkIssuance {
    pub(super) fn challenge(
        &mut self,
        ctx: &RegistrationContext<'_>,
        settings: &Settings,
        peppers: &PepperRing,
    ) -> Result<Challenge> {
        let bits = settings.pow_bits;
        if let Some(terms) = self.retries.get(ctx.attempt.digest())
            && terms.bits == bits
            && terms.live(ctx.now)
        {
            return Ok(terms.issue(peppers, ctx.attempt));
        }

        self.charge(ctx, settings)?;
        let expires_at = ctx.now + CHALLENGE_SECONDS;
        let terms = work::Terms { bits, expires_at };
        self.retries.insert(*ctx.attempt.digest(), terms);
        let challenge = terms.issue(peppers, ctx.attempt);
        tracing::debug!(
            event = "registration_work_challenge_issued",
            attempt = %ctx.attempt.fingerprint(),
            source_bucket = ctx.source_bucket,
            challenge_fingerprint = %fingerprint(&challenge.id),
            bits,
            expires_at,
        );
        Ok(challenge)
    }

    fn charge(&mut self, ctx: &RegistrationContext<'_>, settings: &Settings) -> Result<()> {
        let source_rate = issuance_rate(&settings.source_rate);
        let global_rate = global_issuance_rate(&settings.global_rate, ctx.global_credit);
        let mut source = TokenBucket::restore(
            self.sources.get(ctx.source_id).copied(),
            &source_rate,
            ctx.now,
        );
        let mut global = TokenBucket::restore(self.global, &global_rate, ctx.now);
        let source_wait = source.retry_after(&source_rate, ctx.now);
        let global_wait = global.retry_after(&global_rate, ctx.now);
        let retry_after = source_wait.max(global_wait);
        if retry_after > 0 {
            tracing::debug!(
                event = "registration_work_issuance_limited",
                attempt = %ctx.attempt.fingerprint(),
                source_bucket = ctx.source_bucket,
                source_wait,
                global_wait,
                retry_after,
            );
            return Err(Fault::RateLimited { retry_after }.into());
        }

        // A refusal must neither spend the other budget nor evict a tracked source.
        source.spend(&source_rate);
        global.spend(&global_rate);
        self.sources.insert(*ctx.source_id, source);
        self.global = Some(global);
        Ok(())
    }
}

fn global_issuance_rate(rate: &Rate, available: u64) -> Rate {
    let refills = (CHALLENGE_SECONDS - 1) / rate.refill_seconds;
    let estimated_slots = available.saturating_add(refills);
    let mut offers = issuance_rate(rate);
    // First-share discovery can fetch work before the user opts in. Allow one
    // abandoned offer even when only one registration can finish before expiry.
    offers.burst = offers
        .burst
        .min(estimated_slots.max(MIN_GLOBAL_OFFER_BURST));
    offers.refill_seconds = offers.refill_seconds.min(CHALLENGE_SECONDS);
    offers
}

const fn issuance_rate(rate: &Rate) -> Rate {
    // Abandoned and expired challenges use issuance capacity without creating accounts.
    Rate {
        burst: rate.burst.saturating_mul(WORK_ISSUANCE_HEADROOM),
        refill_seconds: rate.refill_seconds.div_ceil(WORK_ISSUANCE_HEADROOM),
    }
}
