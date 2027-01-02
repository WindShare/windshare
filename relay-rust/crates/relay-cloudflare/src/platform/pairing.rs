use super::{
    access,
    edge::{self, Operation},
};
use windshare_pairing_cloudflare::{Admission, platform::upgrade};
use windshare_relay_access::{Digest, bursts::BurstRoute, source::SourceBucket};
use worker::{Env, Method, Request, RequestInit, Response, Result};

pub(super) const MOUNT: &str = "/v2/pairing";
const SHARD: &str = "self-hosted-v1";
const SENDER: BurstRoute = BurstRoute {
    bucket: "pairing_sender",
    operation: "pairing_sender",
};
const JOIN: BurstRoute = BurstRoute {
    bucket: "pairing_join",
    operation: "pairing_join",
};

pub(super) fn enabled(env: &Env, origin: &str) -> bool {
    // A relay-only deployment and alternate hostnames do not own the pickup page.
    ["FRONTEND_URL", "RELAY_URL"]
        .iter()
        .all(|name| env.var(name).is_ok_and(|value| value.to_string() == origin))
}

pub(super) async fn dispatch(
    env: &Env,
    req: &Request,
    url: &url::Url,
    origin: &str,
) -> Result<(Operation, Response)> {
    let route = match url.path().strip_prefix(MOUNT) {
        Some("/sender") => SENDER,
        Some("/join") => JOIN,
        _ => {
            return Ok((
                Operation::Unmetered("unknown"),
                Response::error("not found", 404)?,
            ));
        }
    };
    let operation = Operation::Metered(route);
    if !enabled(env, origin) || url.query().is_some() {
        return Ok((operation, Response::error("not found", 404)?));
    }
    let headers = req.headers();
    if !headers
        .get("Upgrade")?
        .is_some_and(|v| v.eq_ignore_ascii_case("websocket"))
    {
        return Ok((operation, Response::error("WebSocket required", 426)?));
    }
    if headers.get("Origin")?.is_some_and(|value| value != origin)
        || (route == JOIN && headers.has("Authorization")?)
    {
        return Ok((operation, Response::error("forbidden", 403)?));
    }
    let Some(ip) = headers
        .get("CF-Connecting-IP")?
        .and_then(|v| v.trim().parse().ok())
    else {
        return Ok((operation, Response::error("invalid source", 403)?));
    };
    let source = SourceBucket::from_ip(ip);
    // Invalid keys must also spend the pairing budget before any Access I/O.
    if !env
        .rate_limiter("RELAY_BURSTS")?
        .limit(format!("{origin}/{}/{source}", route.bucket))
        .await?
        .success
    {
        worker::console_warn!(
            r#"{{"event":"pairing_throttled","operation":"{}"}}"#,
            route.operation
        );
        return Ok((operation, Response::error("busy", 429)?));
    }
    let admission = if route == SENDER {
        let Some(key) = edge::bearer(req)? else {
            return Ok((operation, Response::error("access denied", 403)?));
        };
        let check = Request::new_with_init(
            "https://access/internal/authorize-pairing",
            RequestInit::new().with_method(Method::Post).with_body(Some(
                serde_json::to_string(&access::DeviceCheck::Open(Digest::of(key.as_bytes())))?
                    .into(),
            )),
        )?;
        let mut response = access::fetch(env, check, operation).await?;
        if response.status_code() != 200 {
            return Ok((operation, response));
        }
        Admission::Device(source, response.json().await?)
    } else {
        Admission::Join(source)
    };
    let response = upgrade(env, SHARD, &admission).await?;
    operation.sample("pairing", response.status_code());
    Ok((operation, response))
}
