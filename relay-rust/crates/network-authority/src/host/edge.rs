use crate::{Fault, PepperRing};
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use serde_json::json;
use windshare_relay_access::{entitlement::DAY_SECONDS, source::daily_bucket_digest};
use worker::{Context, Env, Method, Request, Response, Result, event};

const POLICY: &str = "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; img-src 'self'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'";
const REGISTRATION_LIMIT_DOMAIN: &[u8] = b"windshare/authority-registration-ingress/v1";
const REGISTRATION_WINDOW_SECONDS: u64 =
    include!(concat!(env!("OUT_DIR"), "/registration_window.rs"));
const IMMUTABLE_CACHE_CONTROL: &str = "public, max-age=31536000, immutable";
const NO_STORE_CACHE_CONTROL: &str = "no-store";

#[derive(Clone, Copy, PartialEq, Eq)]
enum CachePolicy {
    Immutable,
    NoStore,
}

impl CachePolicy {
    const fn header(self) -> &'static str {
        match self {
            Self::Immutable => IMMUTABLE_CACHE_CONTROL,
            Self::NoStore => NO_STORE_CACHE_CONTROL,
        }
    }
}

#[event(fetch)]
pub async fn fetch(request: Request, env: Env, _context: Context) -> Result<Response> {
    super::telemetry::install(&env);
    if request.path() == "/.well-known/windshare-network" {
        return super::fleet::public_directory(request.method(), &env).await;
    }
    if request.path().starts_with("/internal/") {
        return Response::error("not found", 404);
    }
    let usage_report = request.method() == Method::Post && request.path() == "/v1/node/usage";
    let origin = request.headers().get("Origin")?;
    let own = request.url()?.origin().ascii_serialization();
    if !allowed_origin(&request.path(), origin.as_deref(), &own, &env) {
        return Response::error("origin refused", 403);
    }
    let mut cache_policy = CachePolicy::NoStore;
    let response = if request.method() == Method::Options {
        Response::empty()?.with_status(204)
    } else if request.method() == Method::Get {
        let path = request.path();
        if let Some((body, kind)) = console_asset(&path) {
            if path.starts_with("/assets/") {
                cache_policy = CachePolicy::Immutable;
            }
            asset(body, kind)?
        } else if path == "/healthz" {
            Response::from_json(&json!({"status":"ok"}))?
        } else if path == "/v1/admin/community" {
            super::community::handle(&request, &env).await?
        } else {
            forward(request, &env).await?
        }
    } else {
        if (request.path().starts_with("/v1/admin/") || request.path().starts_with("/v1/device/"))
            && origin.is_none()
        {
            return Response::error("browser requests require an origin", 403);
        }
        if !matches!(
            request.path().as_str(),
            "/v1/node/usage" | "/v1/node/blocks" | "/v1/node/revocations"
        ) && request
            .headers()
            .get("Content-Type")?
            .is_none_or(|value| !value.starts_with("application/json"))
        {
            return Response::error("JSON required", 415);
        }
        if super::fleet::handles_edge(&request) {
            super::fleet::handle_edge(request, &env).await?
        } else {
            forward(request, &env).await?
        }
    };
    apply_response_headers(response, origin.as_deref(), cache_policy, usage_report)
}

fn apply_response_headers(
    response: Response,
    origin: Option<&str>,
    cache_policy: CachePolicy,
    usage_report: bool,
) -> Result<Response> {
    // Durable Object fetch responses have immutable headers; preserve the body
    // and cookies while taking ownership of the edge response policy.
    let headers = response.headers().clone();
    let mut response = response.with_headers(headers);
    if usage_report && response.status_code() == 200 {
        response.headers_mut().set(
            windshare_relay_access::device_login::CAPABILITY_HEADER,
            windshare_relay_access::device_login::CAPABILITY_VERSION,
        )?;
    }
    response
        .headers_mut()
        .set("Cache-Control", cache_policy.header())?;
    response
        .headers_mut()
        .set("Content-Security-Policy", POLICY)?;
    response
        .headers_mut()
        .set("X-Content-Type-Options", "nosniff")?;
    response
        .headers_mut()
        .set("Referrer-Policy", "no-referrer")?;
    if let Some(origin) = origin {
        response
            .headers_mut()
            .set("Access-Control-Allow-Origin", origin)?;
        response
            .headers_mut()
            .set("Access-Control-Allow-Credentials", "true")?;
        response.headers_mut().set(
            "Access-Control-Allow-Headers",
            "Content-Type, Authorization, X-CSRF-Token",
        )?;
        response.headers_mut().set(
            "Access-Control-Allow-Methods",
            "GET, POST, PUT, PATCH, OPTIONS",
        )?;
        response.headers_mut().set("Vary", "Origin")?;
    } else if cache_policy == CachePolicy::Immutable {
        response.headers_mut().set("Vary", "Origin")?;
    }
    Ok(response)
}
fn console_asset(path: &str) -> Option<(&'static str, &'static str)> {
    include!("../../console-dist/routes.rs")
}
fn asset(body: &str, kind: &str) -> Result<Response> {
    let mut response = Response::ok(body)?;
    response.headers_mut().set("Content-Type", kind)?;
    Ok(response)
}
pub(super) fn source_for_request(request: &Request, env: &Env) -> Result<String> {
    let peer = request.headers().get("CF-Connecting-IP")?;
    let forwarded = request.headers().get("X-Windshare-Source-Ip")?;
    let trusted = env
        .var("TRUSTED_PROXY_IPS")
        .map_or_else(|_| String::new(), |value| value.to_string());
    crate::source::source_key(peer.as_deref(), forwarded.as_deref(), &trusted)
        .map_err(super::failure)
}

// Count all registration requests before forwarding to the database owner.
// Discovery, retries and submissions share an intentionally generous short window.
async fn registration_limited(env: &Env, source: &str) -> Result<bool> {
    let limiter = env.rate_limiter("REGISTRATION_REQUESTS")?;
    let peppers =
        PepperRing::parse(&env.secret("PASSWORD_PEPPER")?.to_string()).map_err(super::failure)?;
    let day = worker::Date::now().as_millis() / 1000 / DAY_SECONDS;
    let key = URL_SAFE_NO_PAD.encode(daily_bucket_digest(
        peppers.active_key(),
        REGISTRATION_LIMIT_DOMAIN,
        day,
        source.as_bytes(),
    ));
    Ok(!limiter.limit(key).await?.success)
}

async fn forward(request: Request, env: &Env) -> Result<Response> {
    let source = source_for_request(&request, env)?;
    if request.method() == Method::Post && request.path() == "/v1/accounts" {
        match registration_limited(env, &source).await {
            Ok(true) => {
                tracing::debug!(
                    event = "registration_ingress_limited",
                    ray_id = ?request.headers().get("CF-Ray").ok().flatten(),
                    retry_after = REGISTRATION_WINDOW_SECONDS
                );
                return super::routes::fault(&Fault::RateLimited {
                    retry_after: REGISTRATION_WINDOW_SECONDS,
                })
                .map_err(super::failure);
            }
            // This layer only sheds load. A binding outage must not block every
            // registration while the authority can still enforce its own quotas.
            Err(_) => tracing::warn!(
                event = "registration_ingress_limiter_unavailable",
                ray_id = ?request.headers().get("CF-Ray").ok().flatten(),
                decision = "defer_to_authority",
            ),
            Ok(false) => {}
        }
    }
    let mut request = request.clone_mut()?;
    request.headers_mut()?.set("X-Authority-Source", &source)?;
    env.durable_object("AUTHORITY")?
        .id_from_name("network-authority-v1")?
        .get_stub()?
        .fetch_with_request(request)
        .await
}

fn allowed_origin(path: &str, origin: Option<&str>, own: &str, env: &Env) -> bool {
    let admin = path.starts_with("/v1/admin/") || path.starts_with("/v1/device/");
    let api_origin = env.var("API_ORIGIN").ok().map(|v| v.to_string());
    if admin && origin.is_some_and(|v| v != own && Some(v) != api_origin.as_deref()) {
        return false;
    }
    origin.is_none_or(|origin| {
        origin == own
            || env.var("ALLOWED_ORIGINS").is_ok_and(|value| {
                value
                    .to_string()
                    .split(',')
                    .any(|allowed| allowed.trim() == origin)
            })
    })
}
