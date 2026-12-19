use super::access;
use crate::config::Route;
use serde_json::json;
use std::cell::RefCell;
use windshare_relay_access::bursts::RejectionCounts;
use windshare_relay_access::{Digest, source::normalize_ip_header};
use windshare_relay_console::http::ConsoleError;
use worker::{Context, Env, Method, Request, Response, Result, event};

pub const NAMESPACE: &str = "SHARES";

const WINDOW_SECONDS: u16 = 10;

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
    bucket: &'static str,
) -> Result<Option<Response>> {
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
            if let Some(count) = REJECTIONS.with_borrow_mut(|counts| counts.record(bucket, window))
            {
                worker::console_log!(
                    "{}",
                    json!({"event":"relay_edge_throttled","bucket":bucket,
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
        Err(error) => {
            worker::console_warn!(
                "{}",
                json!({"event":"relay_limit_unavailable","bucket":bucket,"reason":error.to_string()})
            );
            Ok(None)
        }
    }
}

#[event(fetch)]
pub async fn fetch(req: Request, env: Env, _ctx: Context) -> Result<Response> {
    let response = dispatch(req, env).await?;
    sample("request", response.status_code());
    Ok(response)
}

const EDGE_SAMPLE_RATE: f64 = 0.01;

pub(super) fn sample(operation: &str, status: u16) {
    if js_sys::Math::random() < EDGE_SAMPLE_RATE {
        worker::console_log!(
            "{}",
            json!({"event":"relay_edge","operation":operation,"status":status,"sample_rate":EDGE_SAMPLE_RATE})
        );
    }
}

async fn dispatch(req: Request, env: Env) -> Result<Response> {
    let origin = req.url()?.origin().ascii_serialization();
    let console = env
        .var("CONSOLE_ORIGIN")
        .ok()
        .map(|value| value.to_string());
    if console.as_deref() == Some(origin.as_str()) && !req.path().starts_with("/internal/") {
        let path = req.path();
        if !path.starts_with("/api/") {
            // Serve embedded console pages and hashed bundles directly from the
            // stateless edge Worker so static traffic and probes never wake the
            // singleton AccessObject Durable Object or open SQLite.
            return if req.method() == Method::Get {
                console_asset(&path)
            } else {
                Response::error("method not allowed", 405)
            };
        }
        // Bind capability to the serving Worker version. A warm AccessObject
        // may predate installation or removal of a Worker secret.
        let managed = env.secret("TURN_KEY").is_ok();
        if path.starts_with("/api/turn/") && !managed {
            return Response::error("not found", 404);
        }
        let Some(route) = access::Route::parse(&req) else {
            return access::reply_error(ConsoleError::not_found());
        };
        if let Some(response) = route.reject(&req, &origin)? {
            return Ok(response);
        }
        if let Some(response) = throttled(&env, &req, route.bucket()).await? {
            return Ok(response);
        }
        let session = matches!(route, access::Route::Manage(access::Management::Session));
        let mut response = access::fetch(&env, req).await?;
        if session && response.status_code() == 200 {
            let mut status = response.json::<serde_json::Value>().await?;
            status["capabilities"]["managed_turn"] = json!(managed);
            return access::reply(&status, 200);
        }
        return Ok(response);
    }
    if req.path() == "/v2/turn/credentials" {
        return super::turn::issue(&env, &req).await;
    }
    if req.method() == Method::Get && req.path() == "/.well-known/windshare" {
        let mut response = Response::from_json(&json!({
            "version":1,"platform":"cloudflare","authority":null,"access":"restricted","managed_turn":env.secret("TURN_KEY").is_ok(),
            "relay_url":env.var("RELAY_URL").map_or(origin,|value| value.to_string()),
            "console_url":console,"frontend_url":env.var("FRONTEND_URL").ok().map(|value| value.to_string()),
        }))?;
        response.headers_mut().set(
            "Cache-Control",
            windshare_relay_console::NO_STORE_CACHE_CONTROL,
        )?;
        return Ok(response);
    }
    if req.method() != Method::Get {
        return Response::error("GET required", 405);
    }
    let Ok(route) = Route::parse(req.url()?.as_str()) else {
        return Response::error("invalid relay route", 400);
    };
    if !req
        .headers()
        .get("Upgrade")?
        .is_some_and(|value| value.eq_ignore_ascii_case("websocket"))
    {
        return Response::error("WebSocket upgrade required", 426);
    }
    // The role is known only after upgrade. A malformed key confers no
    // registration rights. Keep the protocol's access refusal so native senders
    // can distinguish a bad saved key from a transient HTTP upgrade failure.
    let digest = if let Some(key) = bearer(&req)? {
        if let Some(response) = throttled(&env, &req, "registration").await? {
            return Ok(response);
        }
        Some(windshare_relay_console::text_id(
            &Digest::of(key.as_bytes()).0,
        ))
    } else {
        None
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
    sample("share", response.status_code());
    Ok(response)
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
