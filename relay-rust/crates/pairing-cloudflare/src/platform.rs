#![allow(
    clippy::future_not_send,
    reason = "Worker futures stay on the isolate thread"
)]

use super::{Admission, Effects, MAX_SENDER_COMMAND, Policy, Runtime};
use std::time::Duration;
use wasm_bindgen::prelude::*;
use windshare_relay_pairing::Anonymous;
use worker::{Env, Method, Request, Response};

const ADMISSION: &str = "X-Windshare-Pairing";

/// # Errors
/// Propagates binding and upgrade failures to the edge.
pub async fn upgrade(env: &Env, shard: &str, admission: &Admission) -> worker::Result<Response> {
    // Build an internal upgrade from scratch. No cookies, connection tags
    // or client-supplied identity headers should cross the binding.
    let mut internal = Request::new("https://pairing.internal/", Method::Get)?;
    internal.headers_mut()?.set("Upgrade", "websocket")?;
    internal
        .headers_mut()?
        .set(ADMISSION, &serde_json::to_string(admission)?)?;
    env.durable_object("PAIRING")?
        .id_from_name(shard)?
        .get_stub()?
        .fetch_with_request(internal)
        .await
}

#[wasm_bindgen]
pub struct PairingKernel {
    policy: Policy,
    runtime: Option<Runtime>,
}

fn encode(output: &Effects) -> std::result::Result<JsValue, JsValue> {
    serde_wasm_bindgen::to_value(output).map_err(|_| JsValue::from_str("pairing effects"))
}

#[wasm_bindgen]
impl PairingKernel {
    pub fn official() -> Self {
        Self {
            policy: Policy::Official,
            runtime: None,
        }
    }

    pub fn restricted() -> Self {
        Self {
            policy: Policy::SelfHosted {
                anonymous: Anonymous::Denied,
            },
            runtime: None,
        }
    }

    #[wasm_bindgen(getter)]
    pub fn max_message(&self) -> usize {
        MAX_SENDER_COMMAND
    }

    /// # Errors
    /// Rejects malformed inventories or inconsistent persisted state.
    pub fn restore(
        &mut self,
        now: u64,
        inventory: JsValue,
    ) -> std::result::Result<JsValue, JsValue> {
        let inventory = serde_wasm_bindgen::from_value(inventory)
            .map_err(|_| JsValue::from_str("pairing inventory"))?;
        let (runtime, effects) =
            Runtime::restore(Duration::from_millis(now), self.policy, &inventory)
                .map_err(|_| JsValue::from_str("pairing recovery"))?;
        self.runtime = Some(runtime);
        encode(&effects)
    }

    /// # Errors
    /// An invalid transition requires the host to discard this instance.
    pub fn apply(&mut self, now: u64, input: JsValue) -> std::result::Result<JsValue, JsValue> {
        let input = serde_wasm_bindgen::from_value(input)
            .map_err(|_| JsValue::from_str("pairing input"))?;
        let runtime = self
            .runtime
            .as_mut()
            .ok_or_else(|| JsValue::from_str("cold shard"))?;
        let output = runtime
            .apply(Duration::from_millis(now), input)
            .map_err(|_| JsValue::from_str("pairing transition"))?;
        encode(&output)
    }
}
