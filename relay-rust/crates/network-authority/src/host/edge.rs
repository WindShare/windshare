use super::{
    endpoint::{Access, Api, Endpoint, encoded_id},
    routes,
};
use crate::Fault;
use serde_json::json;
use std::cell::RefCell;
use windshare_relay_access::bursts::{BurstRoute, RejectionCounts};
use worker::{Context, Env, Method, Request, RequestInit, Response, Result, event};

const POLICY: &str = "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; img-src 'self'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'";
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
    let origin = request.headers().get("Origin")?;
    let own = request.url()?.origin().ascii_serialization();
    if !allowed_origin(&request.path(), origin.as_deref(), &own, &env) {
        return Response::error("origin refused", 403);
    }
    let path = request.path();
    if request.method() == Method::Options {
        return apply_response_headers(
            Response::empty()?.with_status(204),
            origin.as_deref(),
            CachePolicy::NoStore,
            false,
        );
    }
    if request.method() == Method::Get {
        if let Some((body, kind)) = console_asset(&path) {
            let policy = if path.starts_with("/assets/") {
                CachePolicy::Immutable
            } else {
                CachePolicy::NoStore
            };
            return apply_response_headers(asset(body, kind)?, origin.as_deref(), policy, false);
        }
        if path == "/healthz" {
            return apply_response_headers(
                Response::from_json(&json!({"status":"ok"}))?,
                origin.as_deref(),
                CachePolicy::NoStore,
                false,
            );
        }
    }
    let endpoint = Endpoint::parse(&request);
    let response = match endpoint {
        Some(route) => admit(request, &env, route, origin.is_some()).await?,
        None => Response::error("not found", 404)?,
    };
    if js_sys::Math::random() < EDGE_SAMPLE_RATE {
        let burst = endpoint.map(|route| route.admission().burst);
        tracing::info!(
            event = "authority_edge_request",
            operation = burst.map_or("unknown", |route| route.operation),
            bucket = burst.map(|route| route.bucket),
            status = response.status_code(),
            sample_rate = EDGE_SAMPLE_RATE
        );
    }
    apply_response_headers(
        response,
        origin.as_deref(),
        CachePolicy::NoStore,
        endpoint == Some(Endpoint::Api(Api::Usage)),
    )
}

pub(super) const EDGE_SAMPLE_RATE: f64 = 0.01;
const BURST_SECONDS: u64 = 10;

thread_local! {
    static REJECTIONS: RefCell<RejectionCounts> = RefCell::default();
}

fn reject(req: &Request, access: Access, has_origin: bool) -> Result<Option<Response>> {
    if access == Access::Internal {
        return Response::error("not found", 404).map(Some);
    }
    let headers = req.headers();
    if req.method() != Method::Get {
        if !has_origin && matches!(access, Access::Browser | Access::AdminSession) {
            return Response::error("browser requests require an origin", 403).map(Some);
        }
        if access != Access::NodeReport
            && headers.get("Content-Type")?.is_none_or(|v| {
                v.split(';')
                    .next()
                    .is_none_or(|media| !media.trim().eq_ignore_ascii_case("application/json"))
            })
        {
            return Response::error("JSON required", 415).map(Some);
        }
    }
    if access == Access::AdminSession {
        let cookie = headers.get("Cookie")?.unwrap_or_default();
        let session = routes::admin_session(&cookie);
        if !encoded_id::<32>(session) {
            return routes::fault(&Fault::administrator_session_required())
                .map(Some)
                .map_err(super::failure);
        }
        if req.method() != Method::Get {
            let provided = headers.get("X-CSRF-Token")?.unwrap_or_default();
            if let Err(fault) = routes::verify_admin_csrf(session, &provided) {
                return routes::fault(&fault).map(Some).map_err(super::failure);
            }
        }
    }
    if access == Access::Bearer && !encoded_id::<32>(&routes::bearer(req)?) {
        return routes::fault(&Fault::Denied {
            reason: "credentials".into(),
        })
        .map(Some)
        .map_err(super::failure);
    }
    Ok(None)
}

async fn admit(request: Request, env: &Env, route: Endpoint, has_origin: bool) -> Result<Response> {
    let policy = route.admission();
    if let Some(response) = reject(&request, policy.access, has_origin)? {
        return Ok(response);
    }
    let length = request
        .headers()
        .get("Content-Length")?
        .and_then(|v| v.parse::<u64>().ok());
    if length.is_some_and(|n| n > super::MAX_REQUEST_BYTES as u64) {
        return Response::error("request too large", 413);
    }
    let source = source_for_request(&request, env)?;
    let BurstRoute { operation, bucket } = policy.burst;
    if let Ok(limiter) = env.rate_limiter("AUTHORITY_BURSTS") {
        match limiter.limit(format!("{bucket}/{source}")).await {
            Ok(outcome) if !outcome.success => {
                let window = worker::Date::now().as_millis() / 1000 / BURST_SECONDS;
                if let Some(count) =
                    REJECTIONS.with_borrow_mut(|counts| counts.record(policy.burst, window))
                {
                    tracing::info!(
                        event = "authority_edge_throttled",
                        operation,
                        bucket,
                        retry_after_secs = BURST_SECONDS,
                        rejected = count
                    );
                }
                let mut response = routes::fault(&Fault::RateLimited {
                    retry_after: BURST_SECONDS,
                })
                .map_err(super::failure)?;
                response
                    .headers_mut()
                    .set("Retry-After", &BURST_SECONDS.to_string())?;
                return Ok(response);
            }
            Err(_) => tracing::warn!(event = "authority_limit_unavailable", operation, bucket),
            Ok(_) => {}
        }
    }
    tracing::debug!(event = "authority_edge_admitted", operation, bucket);
    match route {
        Endpoint::Community => super::community::handle(&request, env).await,
        Endpoint::Discovery(action) => super::fleet::handle_edge(action, request, env).await,
        _ => forward(request, env, &source, length).await,
    }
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
    crate::source::source_key(peer.as_deref(), forwarded.as_deref(), &trusted).map_err(|error| {
        tracing::warn!(event = "authority_source_rejected", reason = %error);
        super::failure(error)
    })
}
async fn forward(
    mut request: Request,
    env: &Env,
    source: &str,
    length: Option<u64>,
) -> Result<Response> {
    // Stream known-length requests straight through. For chunked uploads the
    // edge has to enforce the same byte limit before waking the singleton.
    let mut request = if request.method() == Method::Get || length.is_some() {
        request.clone_mut()?
    } else {
        let Some(bytes) = super::read_body(&mut request).await? else {
            return Response::error("request too large", 413);
        };
        Request::new_with_init(
            request.url()?.as_str(),
            RequestInit::new()
                .with_method(request.method())
                .with_headers(request.headers().clone())
                .with_body(Some(js_sys::Uint8Array::from(bytes.as_slice()).into())),
        )?
    };
    request.headers_mut()?.set("X-Authority-Source", source)?;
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
