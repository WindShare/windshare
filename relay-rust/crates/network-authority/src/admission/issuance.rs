use super::{CreationContext, TokenBucket};
use crate::{
    Challenge, Fault, PepperRing, Rate, Settings,
    challenges::{CHALLENGE_SECONDS, fingerprint, work},
};
use anyhow::Result;
use hashlink::LruCache;
use std::cell::RefCell;

const WORK_ISSUANCE_HEADROOM: u64 = 4;
// These bound memory, not admission. A new source may replace an idle one without
// waiting for an unrelated registration to complete or for a global refill.
const TRACKED_SOURCES: usize = 8192;
const RECENT_ATTEMPTS: usize = 8192;

/// Shared by requests to a single authority instance. Eviction can cost a retry
/// its free reissue, but never invalidates a token or grants account creation.
pub struct WorkIssuance {
    sources: RefCell<LruCache<[u8; 32], TokenBucket>>,
    retries: RefCell<LruCache<[u8; 32], Receipt>>,
}

struct Receipt {
    expires_at: u64,
    bits: u8,
}

impl Default for WorkIssuance {
    fn default() -> Self {
        Self {
            sources: RefCell::new(LruCache::new(TRACKED_SOURCES)),
            retries: RefCell::new(LruCache::new(RECENT_ATTEMPTS)),
        }
    }
}

impl WorkIssuance {
    pub(super) fn challenge(
        &self,
        ctx: &CreationContext<'_>,
        settings: &Settings,
        peppers: &PepperRing,
    ) -> Result<Challenge> {
        let bits = settings.pow_bits;
        let mut retries = self.retries.borrow_mut();
        if let Some(receipt) = retries.get(ctx.attempt.digest())
            && receipt.bits == bits
            && receipt.expires_at > ctx.now
            && receipt.expires_at - ctx.now <= CHALLENGE_SECONDS
        {
            return Ok(work::issue(peppers, ctx.attempt, bits, receipt.expires_at));
        }

        let rate = issuance_rate(&settings.source_rate);
        let mut sources = self.sources.borrow_mut();
        let mut bucket = sources
            .remove(ctx.source_id)
            .unwrap_or_else(|| TokenBucket::new(&rate, ctx.now));
        bucket.refill(&rate, ctx.now);
        let retry_after = bucket.retry_after(&rate, ctx.now);
        if retry_after == 0 {
            bucket.credit -= 1;
            bucket.mark_expiry(&rate);
        }
        sources.insert(*ctx.source_id, bucket);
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
        retries.insert(*ctx.attempt.digest(), Receipt { expires_at, bits });
        let challenge = work::issue(peppers, ctx.attempt, bits, expires_at);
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
