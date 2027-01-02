#![allow(
    clippy::future_not_send,
    reason = "Worker futures stay on the isolate thread"
)]

use super::Endpoint;
use std::time::Duration;
use wasm_bindgen::prelude::*;
use windshare_pairing_cloudflare::{Effects, MAX_SENDER_COMMAND, Policy, Runtime};
use windshare_relay_access::source::proxy_source;
use worker::{Context, Env, Method, Request, Response, Result, event};

const SHARD: &str = "official-v1";
const ADMISSION: &str = "X-Windshare-Pairing";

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
    // Build an internal upgrade from scratch. No cookies, connection tags
    // or client-supplied identity headers should cross the binding.
    let mut internal = Request::new("https://pairing.internal/", Method::Get)?;
    internal.headers_mut()?.set("Upgrade", "websocket")?;
    internal
        .headers_mut()?
        .set(ADMISSION, &serde_json::to_string(&admission)?)?;
    env.durable_object("PAIRING")?
        .id_from_name(SHARD)?
        .get_stub()?
        .fetch_with_request(internal)
        .await
}

#[wasm_bindgen]
#[derive(Default)]
pub struct PairingKernel(Option<Runtime>);

fn encode(output: &Effects) -> std::result::Result<JsValue, JsValue> {
    serde_wasm_bindgen::to_value(output).map_err(|_| JsValue::from_str("pairing effects"))
}

#[wasm_bindgen]
impl PairingKernel {
    #[wasm_bindgen(constructor)]
    pub fn new() -> Self {
        Self::default()
    }

    #[wasm_bindgen(getter)]
    pub fn max_message() -> usize {
        MAX_SENDER_COMMAND
    }

    pub fn restore(
        &mut self,
        now: u64,
        inventory: JsValue,
    ) -> std::result::Result<JsValue, JsValue> {
        let inventory = serde_wasm_bindgen::from_value(inventory)
            .map_err(|_| JsValue::from_str("pairing inventory"))?;
        let (runtime, effects) =
            Runtime::restore(Duration::from_millis(now), Policy::Official, &inventory)
                .map_err(|_| JsValue::from_str("pairing recovery"))?;
        self.0 = Some(runtime);
        encode(&effects)
    }

    pub fn apply(&mut self, now: u64, input: JsValue) -> std::result::Result<JsValue, JsValue> {
        let input = serde_wasm_bindgen::from_value(input)
            .map_err(|_| JsValue::from_str("pairing input"))?;
        let runtime = self
            .0
            .as_mut()
            .ok_or_else(|| JsValue::from_str("cold shard"))?;
        let output = runtime
            .apply(Duration::from_millis(now), input)
            .map_err(|_| JsValue::from_str("pairing transition"))?;
        encode(&output)
    }
}
