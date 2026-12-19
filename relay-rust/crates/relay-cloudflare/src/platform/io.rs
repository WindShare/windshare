use super::{
    storage::{Database, IMAGE, api},
    trace::Trace,
};
use crate::{
    config,
    persistence::{self, Image},
    runtime::Host,
};
use anyhow::{Result, anyhow, ensure};
use futures_util::StreamExt;
use js_sys::{ArrayBuffer, Uint8Array};
use wasm_bindgen::JsCast;
use windshare_relay_core::{
    authority::StoredAuthority,
    challenge::ChallengeSeed,
    clock::UnixMillis,
    lifecycle::{ConnectionRef, Incarnation},
    share::{Identity, Storage},
};
use worker::{State, WebSocket, web_sys, worker_sys::ext::WebSocketExt};

const SOCKET_OPEN: u16 = 1;
const CLOSE_NORMAL: u16 = 1000;
const MAX_JS_DATE_MS: u64 = 8_640_000_000_000_000;

pub enum BodyReadError {
    TooLarge,
    Stream(String),
}

pub async fn read_bounded_stream(
    stream: web_sys::ReadableStream,
    limit: usize,
) -> std::result::Result<Vec<u8>, BodyReadError> {
    let mut chunks = wasm_streams::ReadableStream::from_raw(stream)
        .try_into_stream()
        .map_err(|(error, _)| BodyReadError::Stream(format!("{error:?}")))?;
    let mut bytes = Vec::new();
    while let Some(item) = chunks.next().await {
        let raw = item.map_err(|error| BodyReadError::Stream(format!("{error:?}")))?;
        let Ok(chunk) = raw.dyn_into::<Uint8Array>() else {
            // Explicitly await cancel so wasm-streams' Drop does not leak a
            // forgotten JS catch closure on early return.
            let _ = chunks.cancel().await;
            return Err(BodyReadError::Stream("non-binary stream chunk".into()));
        };
        let start = bytes.len();
        let length = chunk.length() as usize;
        // Check the JS buffer length before copying it into Wasm memory.
        if length > limit - start {
            let _ = chunks.cancel().await;
            return Err(BodyReadError::TooLarge);
        }
        bytes.resize(start + length, 0);
        chunk.copy_to(&mut bytes[start..]);
    }
    Ok(bytes)
}

pub fn random<const N: usize>() -> Result<[u8; N]> {
    let mut bytes = [0; N];
    getrandom::fill(&mut bytes).map_err(|error| anyhow!("Worker entropy: {error}"))?;
    Ok(bytes)
}

pub fn incarnation() -> Result<Incarnation> {
    Incarnation::new(random()?).ok_or_else(|| anyhow!("zero incarnation"))
}

#[expect(
    clippy::cast_possible_truncation,
    clippy::cast_sign_loss,
    reason = "Workers Date.now is a nonnegative integer millisecond timestamp below 2^53"
)]
pub fn now() -> UnixMillis {
    UnixMillis(js_sys::Date::now() as u64)
}

#[expect(
    clippy::cast_precision_loss,
    reason = "JavaScript Date's supported integer range is below 2^53"
)]
pub fn alarm_time(at: u64) -> Result<worker::ScheduledTime> {
    ensure!(
        at <= MAX_JS_DATE_MS,
        "alarm timestamp exceeds JavaScript Date range"
    );
    // The SDK interprets an integer as a relative delay, but kernel deadlines
    // are absolute and must survive reconstruction without extending their life.
    Ok(worker::ScheduledTime::new(js_sys::Date::new(
        &wasm_bindgen::JsValue::from_f64(at as f64),
    )))
}

pub fn connection(state: &State, ws: &WebSocket) -> Result<ConnectionRef> {
    let connections: Vec<_> = state
        .get_tags(ws)
        .iter()
        .filter_map(|tag| persistence::parse_tag(tag))
        .collect();
    ensure!(connections.len() == 1, "invalid connection tags");
    Ok(connections[0])
}

pub fn socket(state: &State, connection: ConnectionRef) -> Option<WebSocket> {
    state
        .get_websockets_with_tag(&persistence::tag(connection))
        .into_iter()
        .find(is_open)
}

pub fn is_open(ws: &WebSocket) -> bool {
    ws.as_ref().ready_state() == SOCKET_OPEN
}

pub fn close_socket(ws: &WebSocket) -> worker::Result<()> {
    ws.close(Some(CLOSE_NORMAL), Some("relay control ended"))
}

pub fn attachment(ws: &WebSocket) -> Result<Vec<u8>> {
    let value = ws
        .as_ref()
        .deserialize_attachment()
        .map_err(|error| anyhow!("{error:?}"))?;
    ensure!(
        value.is_instance_of::<Uint8Array>() || value.is_instance_of::<ArrayBuffer>(),
        "missing binary attachment"
    );
    let bytes = Uint8Array::new(&value);
    ensure!(
        bytes.length() as usize <= config::budget().payload_bytes(),
        "attachment bound"
    );
    Ok(bytes.to_vec())
}

pub struct CloudflareHost<'a> {
    pub state: &'a State,
    pub database: Database,
    pub identity: Identity,
    pub image: &'a mut Image,
}

impl CloudflareHost<'_> {
    pub fn save_index(&mut self, index: crate::revocation::Index) -> Result<()> {
        let mut updated = self.image.clone();
        updated.revocation = index;
        self.database.put(IMAGE, &updated)?;
        self.image.revocation = index;
        Ok(())
    }
}

impl Host for CloudflareHost<'_> {
    fn now(&self) -> UnixMillis {
        now()
    }

    fn challenge(&mut self) -> Result<ChallengeSeed> {
        ChallengeSeed::new(random()?, random()?).ok_or_else(|| anyhow!("zero challenge entropy"))
    }

    fn execute(&mut self, operation: &Storage) -> Result<Option<StoredAuthority>> {
        self.database.execute(self.identity, operation)
    }

    fn send(&mut self, connection: ConnectionRef, bytes: &[u8]) -> Result<()> {
        let result = socket(self.state, connection)
            .ok_or_else(|| anyhow!("socket unavailable"))
            .and_then(|ws| api(ws.send_with_bytes(bytes)));
        if let Err(error) = &result {
            Trace {
                object: self.state.id().to_string(),
                identity: self.identity,
            }
            .event(
                "socket_send_failed",
                &serde_json::json!({
                    "connection": format!("{connection:?}"),
                    "encoded_bytes": bytes.len(), "reason": error.to_string(),
                }),
            );
        }
        result
    }

    fn close(&mut self, connection: ConnectionRef) -> Result<()> {
        if let Some(ws) = socket(self.state, connection) {
            api(close_socket(&ws))?;
        }
        Ok(())
    }

    fn save_attachment(&mut self, connection: ConnectionRef, bytes: &[u8]) -> Result<()> {
        if let Some(ws) = socket(self.state, connection) {
            ensure!(
                bytes.len() <= config::budget().payload_bytes(),
                "attachment budget"
            );
            // Use a typed byte array, avoiding serde's JS number-array expansion.
            // serializeAttachment itself enforces the actual structured-clone limit.
            ws.as_ref()
                .serialize_attachment(Uint8Array::from(bytes).into())
                .map_err(|error| anyhow!("attachment rejected: {error:?}"))?;
        }
        Ok(())
    }

    fn save_last_session(&mut self, last_session: u64) -> Result<()> {
        let mut updated = self.image.clone();
        updated.last_session = last_session;
        self.database.put(IMAGE, &updated)?;
        self.image.last_session = last_session;
        Ok(())
    }
}
