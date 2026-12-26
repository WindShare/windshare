use anyhow::{Result, anyhow, ensure};
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use sha2::{Digest, Sha256};
use std::time::Duration;
use windshare_relay_core::{
    flow::{self, Counts},
    identifiers::{RelayIdentity, ShareId},
    sessions::{Direction, OpaqueHeader},
    share::{AttachmentBudget, Limits, RetirementPolicy},
};

pub const WEBSOCKET_PATH: &str = "/v2/ws";
pub const MAX_CONTROL_BYTES: usize =
    windshare_relay_core::descriptor_upload::MAX_DESCRIPTOR_BYTES + 12;
// Active owner plus one replacement/retiring sender so full receiver rooms
// never block sender recovery before the replaced socket closes.
pub const MAX_SENDERS: usize = 2;
pub const MAX_RECEIVERS: usize = 7;
const CONTROL_CONNECTIONS: usize = 8;
const CONNECTION_ATTEMPTS: windshare_relay_core::share::AttemptRate =
    windshare_relay_core::share::AttemptRate {
        burst: 64,
        refill: Duration::from_millis(100),
    };
const RETAINED_FLOWS: usize = 32;
const ATTACHMENT_BYTES: usize = 16_384;
const ATTACHMENT_ENVELOPE_BYTES: usize = 512;
const MAX_DATA_BYTES: u64 = OpaqueHeader::MAX_ENCODED_BYTES as u64;
const STARTUP_RESERVE_FRAMES: u64 = 2;
const MAX_RECEIVERS_U64: u64 = MAX_RECEIVERS as u64;
// Connection-wide delivery bounds. Receivers' ToSender envelopes carry small
// signaling and request messages rather than bulk fragments, so frames can
// exceed full-sized frame bytes while bytes keep Cloudflare's ~1 MiB ceiling.
const CONNECTION_DATA_FRAMES: u64 = 64;
const CONNECTION_DATA_BYTES: u64 = 16 * MAX_DATA_BYTES;
// ToReceiver carries bulk responses and file fragments on each receiver's own
// dedicated ledger. 14 frames fills the ordinary pool left after the 2-frame
// startup reserve inside the 16-frame byte budget (~896 KiB).
pub const TO_RECEIVER_DELIVERY_WINDOW: Counts = Counts::new(14, 14 * MAX_DATA_BYTES);
// Every receiver's ToSender flow shares the sender connection's ledger and
// carries only small control/request envelopes. Sizing each flow to 8 frames
// and 1 full frame of bytes lets all 7 receivers hold their full
// window concurrently (7 * 8 = 56 <= 62 ordinary frames) while leaving half
// the sender byte pool free for settling churn.
pub const TO_SENDER_DELIVERY_WINDOW: Counts = Counts::new(8, MAX_DATA_BYTES);
const _: () = assert!(
    MAX_SENDERS >= 2
        && MAX_RECEIVERS_U64 > 0
        && TO_SENDER_DELIVERY_WINDOW.frames > 0
        && TO_SENDER_DELIVERY_WINDOW.encoded_bytes >= MAX_DATA_BYTES
        && TO_RECEIVER_DELIVERY_WINDOW.frames > 0
        && TO_RECEIVER_DELIVERY_WINDOW.encoded_bytes >= MAX_DATA_BYTES
        && TO_SENDER_DELIVERY_WINDOW.frames * MAX_RECEIVERS_U64
            <= CONNECTION_DATA_FRAMES - STARTUP_RESERVE_FRAMES
        && TO_SENDER_DELIVERY_WINDOW.encoded_bytes * MAX_RECEIVERS_U64
            <= CONNECTION_DATA_BYTES - STARTUP_RESERVE_FRAMES * MAX_DATA_BYTES
        && TO_RECEIVER_DELIVERY_WINDOW.frames <= CONNECTION_DATA_FRAMES - STARTUP_RESERVE_FRAMES
        && TO_RECEIVER_DELIVERY_WINDOW.encoded_bytes
            <= CONNECTION_DATA_BYTES - STARTUP_RESERVE_FRAMES * MAX_DATA_BYTES
);
const SETTLEMENT_TIMEOUT: Duration = Duration::from_secs(5);
const RELAY_IDENTITY_DOMAIN: &[u8] = b"windshare/v2 relay-identity\0";

#[derive(Clone, Debug, Eq, PartialEq)]
pub struct Route {
    pub endpoint: String,
    pub relay: RelayIdentity,
    pub share: ShareId,
}

impl Route {
    /// # Errors
    /// Requires exactly one canonical public routing hint; it grants no authority.
    pub fn parse(raw: &str) -> Result<Self> {
        let mut url = url::Url::parse(raw)?;
        ensure!(
            matches!(url.scheme(), "http" | "https"),
            "HTTP upgrade required"
        );
        ensure!(
            url.path() == WEBSOCKET_PATH && url.fragment().is_none(),
            "unknown endpoint"
        );
        ensure!(
            url.username().is_empty() && url.password().is_none(),
            "URL credentials"
        );
        let pairs: Vec<_> = url.query_pairs().collect();
        ensure!(
            pairs.len() == 1 && pairs[0].0 == "share_id",
            "one share_id required"
        );
        let bytes = URL_SAFE_NO_PAD.decode(pairs[0].1.as_bytes())?;
        ensure!(
            URL_SAFE_NO_PAD.encode(&bytes) == pairs[0].1,
            "noncanonical share_id"
        );
        let share = ShareId::new(bytes.try_into().map_err(|_| anyhow!("share_id width"))?)
            .ok_or_else(|| anyhow!("zero share_id"))?;
        drop(pairs);
        if let Some(url::Host::Ipv6(ip)) = url.host()
            && let Some(ipv4) = ip.to_ipv4_mapped()
        {
            url.set_ip_host(ipv4.into())
                .map_err(|()| anyhow!("IPv4-mapped host"))?;
        }
        let scheme = if url.scheme() == "https" { "wss" } else { "ws" };
        url.set_scheme(scheme)
            .map_err(|()| anyhow!("WebSocket scheme"))?;
        url.set_query(None);
        let endpoint = url.to_string();
        let relay = RelayIdentity::new(
            Sha256::new()
                .chain_update(RELAY_IDENTITY_DOMAIN)
                .chain_update(endpoint.as_bytes())
                .finalize()
                .into(),
        )
        .ok_or_else(|| anyhow!("zero relay identity"))?;
        Ok(Self {
            endpoint,
            relay,
            share,
        })
    }

    pub fn object_name(&self) -> String {
        URL_SAFE_NO_PAD.encode(self.share.as_bytes())
    }
}

pub fn limits() -> Limits {
    let capacity = |frames| Counts::new(frames, frames * MAX_DATA_BYTES);
    Limits {
        senders: MAX_SENDERS,
        receivers: MAX_RECEIVERS,
        handshakes: windshare_relay_core::share::HandshakeLimits {
            concurrent: CONTROL_CONNECTIONS,
            attempts: CONNECTION_ATTEMPTS,
        },
        sessions: RETAINED_FLOWS,
        retained_flows_per_connection: RETAINED_FLOWS,
        // Cloudflare buffers are hidden behind the Worker API; release slots
        // once all in-flight flows have been discarded rather than awaiting a
        // physical write-loop exit.
        retirement: RetirementPolicy::AfterDiscard,
        delivery: flow::Limits::new(
            Counts::new(CONNECTION_DATA_FRAMES, CONNECTION_DATA_BYTES),
            capacity(STARTUP_RESERVE_FRAMES),
            capacity(1),
            SETTLEMENT_TIMEOUT,
        )
        .expect("positive Cloudflare capacity"),
    }
}

pub const fn budget() -> AttachmentBudget {
    AttachmentBudget::new(ATTACHMENT_BYTES, ATTACHMENT_ENVELOPE_BYTES)
        .expect("bounded binary attachment")
}

pub const fn delivery_window(direction: Direction, regular_capacity: Counts) -> Counts {
    match direction {
        Direction::ToReceiver => TO_RECEIVER_DELIVERY_WINDOW,
        Direction::ToSender => {
            // Preserve equal access across all MAX_RECEIVERS receiver slots even
            // when a sender declares a smaller receive bound than the host cap,
            // while retaining at least one max-sized frame of byte headroom.
            let fair_frames = regular_capacity.frames / MAX_RECEIVERS_U64;
            let frames = if fair_frames < TO_SENDER_DELIVERY_WINDOW.frames {
                if fair_frames > 0 { fair_frames } else { 1 }
            } else {
                TO_SENDER_DELIVERY_WINDOW.frames
            };
            Counts::new(frames, TO_SENDER_DELIVERY_WINDOW.encoded_bytes)
        }
    }
}

/// Keep an earlier alarm: moving a deadline later must not cause a storage write.
pub fn earlier_alarm(scheduled: Option<u64>, deadline: Option<u64>) -> Option<u64> {
    deadline.filter(|at| scheduled.is_none_or(|existing| *at < existing))
}

#[cfg(test)]
#[path = "config_tests.rs"]
mod tests;
