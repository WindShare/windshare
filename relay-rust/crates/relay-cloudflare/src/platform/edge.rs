use super::{access, pairing};
use crate::config::Route;
use serde_json::json;
use std::cell::RefCell;
use windshare_relay_access::bursts::{BurstRoute, RejectionCounts};
use windshare_relay_access::{Digest, source::normalize_ip_header};
use windshare_relay_console::http::ConsoleError;
use worker::{Context, Env, Method, Request, Response, Result, event};

pub const NAMESPACE: &str = "SHARES";

const WINDOW_SECONDS: u16 = 10;
const REGISTRATION: BurstRoute = BurstRoute {
    operation: "share_upgrade_with_key",
    bucket: "registration",
};
pub(super) const TURN: BurstRoute = BurstRoute {
    operation: "issue_turn_credentials",
    bucket: "turn",
};

thread_local! {
    static REJECTIONS: RefCell<RejectionCounts> = RefCell::default();
}

pub(super) fn bearer(req: &Request) -> Result<Option<String>> {
    Ok(req.headers().get("Authorization")?.and_then(|header| {
        header
            .strip_prefix("Bearer ")
            .filter(|key| windshare_relay_console::valid_access_key_format(key))
            .map(str::to_owned)
    }))
}

// The platform's local burst guard only sheds load. Credentials, revocation and
// issuance budgets are always checked by Access, including in unbound previews.
pub(super) async fn throttled(
    env: &Env,
    req: &Request,
    route: BurstRoute,
) -> Result<Option<Response>> {
    let BurstRoute { operation, bucket } = route;
    let Ok(limiter) = env.rate_limiter("RELAY_BURSTS") else {
        return Ok(None);
    };
    let ip = req.headers().get("CF-Connecting-IP")?;
    let Some(source) = normalize_ip_header(ip.as_deref()) else {
        return Ok(None);
    };
    let host = req.url()?.origin().ascii_serialization();
    match limiter.limit(format!("{host}/{bucket}/{source}")).await {
        Ok(outcome) if !outcome.success => {
            let window = worker::Date::now().as_millis() / 1000 / u64::from(WINDOW_SECONDS);
            if let Some(count) = REJECTIONS.with_borrow_mut(|counts| counts.record(route, window)) {
                worker::console_log!(
                    "{}",
                    json!({"event":"relay_edge_throttled","operation":operation,"bucket":bucket,
                        "retry_after_secs":WINDOW_SECONDS,"rejected":count})
                );
            }
            let mut response = access::reply_error(ConsoleError::too_many_requests(
                "slow_down",
                u64::from(WINDOW_SECONDS) * 1000,
            ))?;
            response
                .headers_mut()
                .set("Retry-After", &WINDOW_SECONDS.to_string())?;
            Ok(Some(response))
        }
        Ok(_) => Ok(None),
        Err(_) => {
            worker::console_warn!(
                "{}",
                json!({"event":"relay_limit_unavailable","operation":operation,"bucket":bucket})
            );
            Ok(None)
        }
    }
}

#[event(fetch)]
pub async fn fetch(req: Request, env: Env, _ctx: Context) -> Result<Response> {
    let (operation, response) = dispatch(req, env).await?;
    operation.sample("request", response.status_code());
    Ok(response)
}

const EDGE_SAMPLE_RATE: f64 = 0.01;

#[derive(Clone, Copy)]
pub(super) enum Operation {
    Metered(BurstRoute),
    Unmetered(&'static str),
}

impl Operation {
    // Request and downstream samples are independent. Keep the stage explicit
    // so an Access or Share response isn't counted as another client request.
    pub(super) fn sample(self, stage: &'static str, status: u16) {
        if js_sys::Math::random() < EDGE_SAMPLE_RATE {
            let (operation, bucket) = match self {
                Self::Metered(route) => (route.operation, Some(route.bucket)),
                Self::Unmetered(operation) => (operation, None),
            };
            worker::console_log!(
                "{}",
                json!({"event":"relay_edge","stage":stage,"operation":operation,
                    "bucket":bucket,"status":status,"sample_rate":EDGE_SAMPLE_RATE})
            );
        }
    }
}

async fn dispatch(req: Request, env: Env) -> Result<(Operation, Response)> {
    use Operation::{Metered, Unmetered};
    const UNKNOWN: Operation = Unmetered("unknown");
    let url = req.url()?;
    let origin = url.origin().ascii_serialization();
    let console = env
        .var("CONSOLE_ORIGIN")
        .ok()
        .map(|value| value.to_string());
    let path = url.path();
    if console.as_deref() == Some(origin.as_str()) && !path.starts_with("/internal/") {
        if !path.starts_with("/api/") {
            // Serve embedded console pages and hashed bundles directly from the
            // stateless edge Worker so static traffic and probes never wake the
            // singleton AccessObject Durable Object or open SQLite.
            let response = if req.method() == Method::Get {
                console_asset(path)?
            } else {
                Response::error("method not allowed", 405)?
            };
            return Ok((Unmetered("console_asset"), response));
        }
        // Bind capability to the serving Worker version. A warm AccessObject
        // may predate installation or removal of a Worker secret.
        let managed = env.secret("TURN_KEY").is_ok();
        if path.starts_with("/api/turn/") && !managed {
            return Ok((UNKNOWN, Response::error("not found", 404)?));
        }
        let Some(route) = access::Route::parse(&req) else {
            return Ok((UNKNOWN, access::reply_error(ConsoleError::not_found())?));
        };
        let burst = route.burst();
        let operation = Metered(burst);
        if let Some(response) = route.reject(&req, &origin)? {
            return Ok((operation, response));
        }
        if let Some(response) = throttled(&env, &req, burst).await? {
            return Ok((operation, response));
        }
        let session = matches!(route, access::Route::Manage(access::Management::Session));
        let mut response = access::fetch(&env, req, operation).await?;
        if session && response.status_code() == 200 {
            let mut status = response.json::<serde_json::Value>().await?;
            status["capabilities"]["managed_turn"] = json!(managed);
            response = access::reply(&status, 200)?;
        }
        return Ok((operation, response));
    }
    if path == "/v2/turn/credentials" {
        return Ok((Metered(TURN), super::turn::issue(&env, &req).await?));
    }
    if req.method() == Method::Get && path == "/.well-known/windshare" {
        let mut document = json!({
            "version":1,"platform":"cloudflare","authority":null,"access":"restricted","managed_turn":env.secret("TURN_KEY").is_ok(),
            "relay_url":env.var("RELAY_URL").map_or_else(|_| origin.clone(),|value| value.to_string()),
            "console_url":console,"frontend_url":env.var("FRONTEND_URL").ok().map(|value| value.to_string()),
        });
        if pairing::enabled(&env, &origin) {
            document["pairing"] = json!({"/":pairing::MOUNT});
        }
        let mut response = Response::from_json(&document)?;
        response.headers_mut().set(
            "Cache-Control",
            windshare_relay_console::NO_STORE_CACHE_CONTROL,
        )?;
        return Ok((Unmetered("relay_discovery"), response));
    }
    if req.method() != Method::Get {
        return Ok((UNKNOWN, Response::error("GET required", 405)?));
    }
    if path.starts_with(pairing::MOUNT) {
        return pairing::dispatch(&env, &req, &url, &origin).await;
    }
    let Ok(route) = Route::parse(url.as_str()) else {
        return Ok((UNKNOWN, Response::error("invalid relay route", 400)?));
    };
    if !req
        .headers()
        .get("Upgrade")?
        .is_some_and(|value| value.eq_ignore_ascii_case("websocket"))
    {
        return Ok((UNKNOWN, Response::error("WebSocket upgrade required", 426)?));
    }
    // The role is known only after upgrade. A malformed key confers no
    // registration rights. Keep the protocol's access refusal so native senders
    // can distinguish a bad saved key from a transient HTTP upgrade failure.
    let (operation, digest) = if let Some(key) = bearer(&req)? {
        if let Some(response) = throttled(&env, &req, REGISTRATION).await? {
            return Ok((Metered(REGISTRATION), response));
        }
        let digest = windshare_relay_console::text_id(&Digest::of(key.as_bytes()).0);
        (Metered(REGISTRATION), Some(digest))
    } else {
        (Unmetered("share_upgrade"), None)
    };
    let mut forwarded = req.clone_mut()?;
    // Only a digest crosses the edge. It identifies a credential; it never caches permission.
    forwarded.headers_mut()?.delete(access::CREDENTIAL_HEADER)?;
    if let Some(digest) = digest {
        forwarded
            .headers_mut()?
            .set(access::CREDENTIAL_HEADER, &digest)?;
    }
    forwarded.headers_mut()?.delete("Authorization")?;
    let response = env
        .durable_object(NAMESPACE)?
        .id_from_name(&route.object_name())?
        .get_stub()?
        .fetch_with_request(forwarded)
        .await?;
    operation.sample("share", response.status_code());
    Ok((operation, response))
}

fn console_asset(path: &str) -> Result<Response> {
    let Some((content, kind)) = windshare_relay_console::asset(path) else {
        return Response::error("not found", 404);
    };
    let mut response = Response::ok(content)?;
    for (name, value) in [
        ("Content-Type", kind),
        (
            "Cache-Control",
            windshare_relay_console::asset_cache_control(path),
        ),
        ("X-Content-Type-Options", "nosniff"),
        ("Content-Security-Policy", windshare_relay_console::POLICY),
        ("Referrer-Policy", "no-referrer"),
        ("Cross-Origin-Opener-Policy", "same-origin"),
    ] {
        response.headers_mut().set(name, value)?;
    }
    Ok(response)
}
