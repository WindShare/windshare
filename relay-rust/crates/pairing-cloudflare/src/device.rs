use super::{Frame, Grant, Runtime, Socket};
use serde::{Deserialize, Serialize};
use std::time::Duration;
use windshare_relay_pairing::Event;

// A fresh one-time code fits in a single grant. Active senders have several
// normal renewals to retry a transient Access failure before expiry.
pub const VALIDITY: Duration = Duration::from_secs(300);
const REFRESH_WINDOW: Duration = Duration::from_secs(60);

#[derive(Deserialize, Serialize)]
pub struct DeviceGrant {
    credential: [u8; 16],
    expires_ms: u64,
}

impl DeviceGrant {
    pub fn issue(credential: [u8; 16], now: Duration) -> Self {
        Self {
            credential,
            expires_ms: super::millis(now.saturating_add(VALIDITY)),
        }
    }
}

impl From<DeviceGrant> for Grant {
    fn from(value: DeviceGrant) -> Self {
        // Cloudflare's owner principal is shared by every installed device.
        // The credential is the independently revocable unit of occupancy.
        Self::Device {
            principal: value.credential,
            valid_until: Duration::from_millis(value.expires_ms),
        }
    }
}

impl Runtime {
    pub(super) fn revalidation(&self, now: Duration, frame: &Frame) -> Option<(Socket, [u8; 16])> {
        if !matches!(frame.event(), Event::Control(_, Ok(()))) {
            return None;
        }
        let socket = frame.socket();
        let (credential, expires) = self.service.device_grant(socket)?;
        (now.saturating_add(REFRESH_WINDOW) >= expires).then_some((socket, credential))
    }

    pub(super) fn refresh(&mut self, now: Duration, socket: Socket, grant: DeviceGrant) {
        // The I/O ran outside the shard lock. A late reply cannot revive a
        // disconnected, expired or already superseded socket grant.
        if let Some((credential, until)) = self.service.device_grant(socket)
            && now < until
            && credential == grant.credential
            && Duration::from_millis(grant.expires_ms) > until
        {
            let _ = self.service.refresh(now, socket, grant.into());
        }
    }
}
