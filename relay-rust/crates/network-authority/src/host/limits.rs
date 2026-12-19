use super::{
    endpoint::{Admission, BurstBudget},
    failure,
};
use crate::{Fault, PepperRing};
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use std::cell::RefCell;
use windshare_relay_access::{
    bursts::{BurstRoute, RejectionCounts},
    entitlement::DAY_SECONDS,
    source::daily_bucket_digest,
};
use worker::{Env, Request, Result};

const REGISTRATION_LIMIT_DOMAIN: &[u8] = b"windshare/authority-registration-ingress/v1";

struct Binding {
    name: &'static str,
    period: u64,
}

include!(concat!(env!("OUT_DIR"), "/edge_limits.rs"));

thread_local! {
    static REJECTIONS: RefCell<RejectionCounts> = RefCell::default();
}

fn registration_key(env: &Env, source: &str) -> Result<String> {
    let peppers =
        PepperRing::parse(&env.secret("PASSWORD_PEPPER")?.to_string()).map_err(failure)?;
    let day = worker::Date::now().as_millis() / 1000 / DAY_SECONDS;
    Ok(URL_SAFE_NO_PAD.encode(daily_bucket_digest(
        peppers.active_key(),
        REGISTRATION_LIMIT_DOMAIN,
        day,
        source.as_bytes(),
    )))
}

async fn retry_after(env: &Env, budget: BurstBudget, source: &str) -> Result<Option<u64>> {
    // Discovery, submissions and retries share one registration window. The
    // authority separately accounts for new challenges and completed registrations.
    let (binding, key) = match budget {
        BurstBudget::Registration => (REGISTRATION_REQUESTS, registration_key(env, source)?),
        BurstBudget::Authority(bucket) => (AUTHORITY_BURSTS, format!("{bucket}/{source}")),
    };
    let outcome = env.rate_limiter(binding.name)?.limit(key).await?;
    Ok((!outcome.success).then_some(binding.period))
}

pub(super) async fn check(
    env: &Env,
    request: &Request,
    policy: &Admission,
    source: &str,
) -> Option<Fault> {
    let route @ BurstRoute { operation, bucket } = policy.burst_route();
    match retry_after(env, policy.budget, source).await {
        Ok(Some(retry_after)) => {
            let window = worker::Date::now().as_millis() / 1000 / retry_after;
            if let Some(count) = REJECTIONS.with_borrow_mut(|counts| counts.record(route, window)) {
                tracing::info!(
                    event = "authority_edge_throttled",
                    operation,
                    bucket,
                    retry_after_secs = retry_after,
                    rejected = count
                );
            }
            Some(Fault::RateLimited { retry_after })
        }
        // A binding outage must leave the authority's own quotas in control.
        Err(_) => {
            tracing::warn!(
                event = "authority_limit_unavailable",
                operation,
                bucket,
                ray_id = ?request.headers().get("CF-Ray").ok().flatten(),
                decision = "defer_to_authority",
            );
            None
        }
        Ok(None) => {
            tracing::debug!(event = "authority_edge_admitted", operation, bucket);
            None
        }
    }
}
