use super::{AccessObject, Database, reply, reply_error, trace};
use crate::turn_budget::{DEVICE_ATTEMPTS, Limits, Usage};
use serde_json::{Value, json};
use windshare_relay_access::{Attribution, Digest};
use windshare_relay_console::{
    http::{ConsoleError, required_id},
    text_id,
};
use worker::{Response, Result};

const SETTING: &str = "setting:managed_turn";
const LIMITS: &str = "setting:turn_limits";
pub(super) const USAGE: &str = "turn:usage";

impl AccessObject {
    pub(super) fn turn_status(db: &Database, now: u64) -> Result<Response> {
        let usage = db.get::<Usage>(USAGE)?.unwrap_or_default().at(now);
        reply(
            &json!({
                "enabled": db.get::<bool>(SETTING)?.unwrap_or(true),
                "limits": db.get::<Limits>(LIMITS)?.unwrap_or_default(),
                "device_per_minute": DEVICE_ATTEMPTS,
                "used": {"hourly": usage.hourly, "daily": usage.daily},
            }),
            200,
        )
    }

    pub(super) fn toggle_turn(db: &Database, body: &Value, now: u64) -> Result<Response> {
        let Some(enabled) = body["enabled"].as_bool() else {
            return reply_error(ConsoleError::bad_request("invalid_request"));
        };
        db.put(SETTING, &enabled, None)?;
        trace("turn_issuance_toggled", &json!({"enabled": enabled}));
        Self::turn_status(db, now)
    }

    pub(super) fn set_turn_limits(db: &Database, body: &Value, now: u64) -> Result<Response> {
        let Some(changes) = body.as_object().filter(|map| !map.is_empty()) else {
            return reply_error(ConsoleError::bad_request("invalid_request"));
        };
        // Tabs may hold different snapshots. Merge only edited periods in the
        // same synchronous turn as the write, then validate the full policy.
        let mut merged = json!(db.get::<Limits>(LIMITS)?.unwrap_or_default());
        for (period, value) in changes {
            merged[period] = value.clone();
        }
        let Ok(limits) = serde_json::from_value::<Limits>(merged) else {
            return reply_error(ConsoleError::bad_request("invalid_request"));
        };
        db.put(LIMITS, &limits, None)?;
        trace("turn_limits_updated", &json!(limits));
        Self::turn_status(db, now)
    }

    pub(super) fn authorize_turn(db: &Database, body: &Value, now: u64) -> Result<Response> {
        let Ok(key) = required_id::<32>(body, "digest") else {
            return reply_error(ConsoleError::bad_request("invalid_request"));
        };
        if !db.initialized()? {
            return reply_error(ConsoleError::forbidden("access_denied"));
        }
        let digest = Digest(key);
        let Some(Attribution::Credential { credential, .. }) = db
            .credential(digest)?
            .and_then(|mut c| c.authorize(digest, now).ok())
        else {
            return reply_error(ConsoleError::forbidden("access_denied"));
        };
        // Only an active credential may learn that the owner paused issuance.
        if !db.get::<bool>(SETTING)?.unwrap_or(true) {
            return reply_error(ConsoleError::forbidden("turn_disabled"));
        }
        let id = text_id(&credential);
        let device_key = format!("turn:device:{id}");
        let usage = db.get::<Usage>(USAGE)?.unwrap_or_default();
        let device = db.get(&device_key)?.unwrap_or_default();
        let limits = db.get(LIMITS)?.unwrap_or_default();
        // The upstream may mint a credential even when the response times out.
        // Reserve before leaving the object and never refund ambiguous failures.
        match usage.reserve(limits, device, now) {
            Ok((usage, device)) => {
                db.record_turn_attempt(&usage, &device_key, &device)?;
                trace(
                    "turn_attempt_reserved",
                    &json!({"credential_id": id, "hourly": usage.hourly, "daily": usage.daily}),
                );
                reply(&json!({"ok":true}), 200)
            }
            Err(limit) => {
                trace(
                    "turn_attempt_limited",
                    &json!({"credential_id": id, "scope": limit.scope, "window_remaining_ms": limit.window_remaining_ms, "retry_ms": limit.retry_ms()}),
                );
                let mut response = reply_error(ConsoleError::too_many_requests(
                    "slow_down",
                    limit.retry_ms(),
                ))?;
                response
                    .headers_mut()
                    .set("Retry-After", &limit.retry_ms().div_ceil(1_000).to_string())?;
                Ok(response)
            }
        }
    }
}
