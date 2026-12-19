use super::{CreationContext, TokenBucket};
use crate::{
    Challenge, Fault, PepperRing, Rate, Settings,
    challenges::{CHALLENGE_SECONDS, fingerprint, work},
};
use anyhow::Result;
use hashlink::LruCache;

const WORK_ISSUANCE_HEADROOM: u64 = 4;
// These bound memory, not admission. A new source may replace an idle one without
// waiting for an unrelated registration to complete or for a global refill.
const TRACKED_SOURCES: usize = 8192;
const RECENT_ATTEMPTS: usize = 8192;

/// Shared by requests to a single authority instance. Eviction can cost a retry
/// its free reissue, but never invalidates a token or grants account creation.
pub struct WorkIssuance {
    sources: LruCache<[u8; 32], TokenBucket>,
    retries: LruCache<[u8; 32], work::Terms>,
}

impl Default for WorkIssuance {
    fn default() -> Self {
        Self {
            sources: LruCache::new(TRACKED_SOURCES),
            retries: LruCache::new(RECENT_ATTEMPTS),
        }
    }
}

impl WorkIssuance {
    pub(super) fn challenge(
        &mut self,
        ctx: &CreationContext<'_>,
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

        let rate = issuance_rate(&settings.source_rate);
        let mut bucket = self
            .sources
            .remove(ctx.source_id)
            .unwrap_or_else(|| TokenBucket::new(&rate, ctx.now));
        bucket.refill(&rate, ctx.now);
        let retry_after = bucket.retry_after(&rate, ctx.now);
        if retry_after == 0 {
            bucket.credit -= 1;
            bucket.mark_expiry(&rate);
        }
        self.sources.insert(*ctx.source_id, bucket);
        if retry_after > 0 {
            tracing::debug!(
                event = "registration_work_issuance_limited",
                attempt = %ctx.attempt.fingerprint(),
                source_bucket = ctx.source_bucket,
                retry_after,
            );
            return Err(Fault::RateLimited { retry_after }.into());
        }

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
}

const fn issuance_rate(rate: &Rate) -> Rate {
    // Abandoned and expired challenges use issuance capacity without creating accounts.
    Rate {
        burst: rate.burst.saturating_mul(WORK_ISSUANCE_HEADROOM),
        refill_seconds: rate.refill_seconds.div_ceil(WORK_ISSUANCE_HEADROOM),
    }
}
