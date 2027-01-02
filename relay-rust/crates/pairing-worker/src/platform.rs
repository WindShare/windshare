#![allow(
    clippy::future_not_send,
    reason = "Worker futures stay on the isolate thread"
)]

use super::Endpoint;
use windshare_pairing_cloudflare::platform::upgrade;
use windshare_relay_access::source::proxy_source;
use worker::{Context, Env, Method, Request, Response, Result, event};

const SHARD: &str = "official-v1";

#[event(fetch)]
pub async fn fetch(req: Request, env: Env, _ctx: Context) -> Result<Response> {
    let url = req.url()?;
    if req.method() != Method::Get || url.query().is_some() {
        return Response::error("not found", 404);
    }
    let headers = req.headers();
    let allowed = env.var("ALLOWED_ORIGINS")?.to_string();
    let endpoint = match Endpoint::resolve(
        url.path(),
        headers.get("Origin")?.as_deref(),
        &allowed,
        headers.has("Authorization")?,
    ) {
        Ok(endpoint) => endpoint,
        Err(status) => return Response::error("unavailable", status),
    };
    if !headers
        .get("Upgrade")?
        .is_some_and(|v| v.eq_ignore_ascii_case("websocket"))
    {
        return Response::error("WebSocket required", 426);
    }
    let trusted = env
        .var("TRUSTED_PROXY_IPS")
        .map_or_else(|_| String::new(), |v| v.to_string());
    let Ok(source) = proxy_source(
        &headers.get("CF-Connecting-IP")?.unwrap_or_default(),
        headers.get("X-Windshare-Source-Ip")?.as_deref(),
        &trusted,
    ) else {
        worker::console_warn!(r#"{{"event":"pairing_source_rejected"}}"#);
        return Response::error("invalid source", 403);
    };
    let limiter = env.rate_limiter("PAIRING_BURSTS")?;
    if !limiter
        .limit(format!("{endpoint:?}/{source}"))
        .await?
        .success
    {
        return Response::error("busy", 429);
    }
    let authorization = headers.get("Authorization")?;
    let root = if authorization.is_some() {
        env.var("AUTHORITY_ROOT")?.to_string()
    } else {
        String::new()
    };
    let Some(admission) = endpoint.admission(
        source,
        authorization.as_deref(),
        &root,
        worker::Date::now().as_millis() / 1000,
    ) else {
        worker::console_warn!(r#"{{"event":"pairing_ticket_rejected"}}"#);
        return Response::error("unavailable", 403);
    };
    upgrade(&env, SHARD, &admission).await
}
