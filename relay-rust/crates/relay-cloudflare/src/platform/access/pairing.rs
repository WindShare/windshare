use super::{AccessObject, Database, key, trace};
use serde::{Deserialize, Serialize};
use serde_json::json;
use std::time::Duration;
use windshare_pairing_cloudflare::DeviceGrant;
use windshare_relay_access::{Credential, Digest};
use worker::{Response, Result};

#[derive(Clone, Copy, Deserialize, Serialize)]
pub enum DeviceCheck {
    Open(Digest),
    Renew([u8; 16]),
}

impl AccessObject {
    pub(super) fn authorize_pairing(
        db: &Database,
        check: DeviceCheck,
        now: u64,
    ) -> Result<Response> {
        // Pairing has no share ID. Keep this lookup read-only and never
        // create registration, termination or last-use records for it.
        let credential = if db.initialized()? {
            match check {
                DeviceCheck::Open(digest) => db.credential(digest)?.filter(|c| c.digest == digest),
                DeviceCheck::Renew(id) => db
                    .get::<Credential>(&key("credential", &id))?
                    .filter(|c| c.id == id),
            }
        } else {
            None
        };
        let Some(active) = credential.filter(|c| c.active_attribution().is_some()) else {
            trace(
                "pairing_device_denied",
                &json!({"refresh": matches!(check, DeviceCheck::Renew(_))}),
            );
            return Response::error("access denied", 403);
        };
        Response::from_json(&DeviceGrant::issue(active.id, Duration::from_millis(now)))
    }
}
