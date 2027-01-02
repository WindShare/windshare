//! Canonical IP source bucketing (IPv6 `/64` folding) and keyed HMAC-SHA256 digests.

use alloc::string::{String, ToString};
use core::{
    fmt,
    net::{IpAddr, Ipv4Addr},
};
use sha2::{Digest, Sha256};

const HMAC_BLOCK_BYTES: usize = 64;

/// Canonical rate-limit source bucket (exact IPv4 address or IPv6 `/64` prefix).
///
/// IPv4-mapped IPv6 addresses are unwrapped to IPv4 so they never collapse into `::/64`.
/// Native IPv6 addresses are folded to their `/64` network prefix so rotating host bits
/// within a residential allocation shares one rate-limit bucket.
#[derive(
    Clone, Copy, Debug, Eq, Hash, Ord, PartialEq, PartialOrd, serde::Deserialize, serde::Serialize,
)]
pub enum SourceBucket {
    V4(Ipv4Addr),
    V6Prefix([u16; 4]),
}

impl SourceBucket {
    pub const fn from_ip(ip: IpAddr) -> Self {
        match ip.to_canonical() {
            IpAddr::V4(v4) => Self::V4(v4),
            IpAddr::V6(v6) => {
                let [a, b, c, d, ..] = v6.segments();
                Self::V6Prefix([a, b, c, d])
            }
        }
    }
}

impl fmt::Display for SourceBucket {
    fn fmt(&self, formatter: &mut fmt::Formatter<'_>) -> fmt::Result {
        match *self {
            Self::V4(v4) => fmt::Display::fmt(&v4, formatter),
            Self::V6Prefix([a, b, c, d]) => {
                write!(formatter, "{a:04x}:{b:04x}:{c:04x}:{d:04x}::/64")
            }
        }
    }
}

/// Canonicalizes a client address into its rate-limit source bucket string.
pub fn bucket_ip(ip: IpAddr) -> String {
    SourceBucket::from_ip(ip).to_string()
}

/// Parses an edge source IP header (e.g. `CF-Connecting-IP`) into a canonical source bucket.
pub fn normalize_ip_header(raw: Option<&str>) -> Option<String> {
    let ip: IpAddr = raw?.trim().parse().ok()?;
    Some(bucket_ip(ip))
}

/// Computes RFC 2104 HMAC-SHA256 over concatenated message parts for an arbitrary-length key.
pub fn hmac_sha256(key: &[u8], parts: &[&[u8]]) -> [u8; 32] {
    let mut block = [0_u8; HMAC_BLOCK_BYTES];
    if key.len() > HMAC_BLOCK_BYTES {
        let hashed = Sha256::digest(key);
        block[..32].copy_from_slice(&hashed);
    } else {
        block[..key.len()].copy_from_slice(key);
    }

    let mut ipad = [0x36_u8; HMAC_BLOCK_BYTES];
    let mut opad = [0x5c_u8; HMAC_BLOCK_BYTES];
    for (index, &byte) in block.iter().enumerate() {
        ipad[index] ^= byte;
        opad[index] ^= byte;
    }

    let mut inner = Sha256::new();
    inner.update(ipad);
    for part in parts {
        inner.update(part);
    }
    let inner_hash = inner.finalize();

    let mut outer = Sha256::new();
    outer.update(opad);
    outer.update(inner_hash);
    outer.finalize().into()
}

/// Derives a domain-separated, UTC-day-scoped keyed digest for a rate-limit identity.
///
/// Keying with a server secret prevents offline IPv4 inversion; folding in `day_epoch`
/// prevents long-term cross-day correlation across observability logs.
pub fn daily_bucket_digest(key: &[u8], domain: &[u8], day_epoch: u64, identity: &[u8]) -> [u8; 32] {
    let day_bytes = day_epoch.to_be_bytes();
    hmac_sha256(key, &[domain, b"\0", &day_bytes, b"\0", identity])
}

#[cfg(test)]
#[path = "source_tests.rs"]
mod tests;
