//! Distinct signing purposes keep cached peer exchanges out of live authority checks.
use crate::trust;
use alloc::{string::String, vec::Vec};
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD as B64};
use core::fmt;
use ed25519_dalek::VerifyingKey;
use serde::{Deserialize, Deserializer, Serialize};
use sha2::{Digest, Sha256};

pub const DESCRIPTOR_VERSION: u8 = 2;
pub const MAX_DESCRIPTOR_BYTES: usize = 16 * 1024;
pub const NODE_PLATFORM_NATIVE: &str = "native";
pub const NODE_IDENTITY_DOMAIN: &[u8] = b"windshare/node-identity/v1\0";
pub const MAX_STUN_URLS: usize = 4;
pub const SIGNATURE_B64_LEN: usize = 86;
// Exact compact JSON framing of `{"version":2,"descriptor":"","signature":""}`.
// `DESCRIPTOR_VERSION` is a single ASCII digit and verified `descriptor` / `signature`
// strings are URL-safe base64 without JSON-escaped characters.
pub const ENVELOPE_JSON_FRAMING: usize = r#"{"version":2,"descriptor":"","signature":""}"#.len();
const _: () = assert!(DESCRIPTOR_VERSION < 10);
// Unpadded base64url needs ceil(4n/3) bytes. Reserve the signature and JSON
// before signing so optional hints can never crowd out service discovery.
pub const MAX_PAYLOAD_BYTES: usize =
    (MAX_DESCRIPTOR_BYTES - ENVELOPE_JSON_FRAMING - SIGNATURE_B64_LEN) * 3 / 4;

/// Upper bound in bytes for a compact JSON array of `count` verified `Envelope`s
/// (`[` + up to `count` records of at most `MAX_DESCRIPTOR_BYTES` separated by commas + `]`).
pub const fn json_array_bound(count: usize) -> usize {
    count * (MAX_DESCRIPTOR_BYTES + 1) + 2
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Purpose {
    Live,
    Gossip,
}

impl Purpose {
    pub const fn domain(self) -> &'static [u8] {
        match self {
            Self::Live => b"windshare/node-descriptor/v2\0",
            Self::Gossip => b"windshare/node-gossip/v1\0",
        }
    }

    pub const fn lifetime(self) -> u64 {
        match self {
            Self::Live => 300,
            Self::Gossip => 24 * 60 * 60,
        }
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(tag = "state", rename_all = "snake_case", deny_unknown_fields)]
pub enum PublicRelay {
    Enabled { anonymous: bool },
    BudgetExhausted,
    Unavailable,
    Disabled,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum InvariantError {
    EnabledWithoutRelayService,
    TooManyStunUrls,
    StunServiceWithoutUrls,
}

impl fmt::Display for InvariantError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::EnabledWithoutRelayService => {
                f.write_str("enabled public relay requires the relay service")
            }
            Self::TooManyStunUrls => f.write_str("too many STUN URLs"),
            Self::StunServiceWithoutUrls => {
                f.write_str("STUN service requires at least one STUN URL")
            }
        }
    }
}

impl core::error::Error for InvariantError {}

/// Validates cross-field service and public-relay invariants shared across
/// node discovery and fleet inspection.
///
/// # Errors
/// Rejects enabled public relay without the relay service or inconsistent STUN counts.
pub const fn validate_service_invariants(
    relay_service: bool,
    stun_service: bool,
    stun_url_count: usize,
    public_relay: PublicRelay,
) -> Result<(), InvariantError> {
    if matches!(public_relay, PublicRelay::Enabled { .. }) && !relay_service {
        return Err(InvariantError::EnabledWithoutRelayService);
    }
    if stun_url_count > MAX_STUN_URLS {
        return Err(InvariantError::TooManyStunUrls);
    }
    if stun_service && stun_url_count == 0 {
        return Err(InvariantError::StunServiceWithoutUrls);
    }
    Ok(())
}

/// Reports whether a node belongs in community peer discovery.
///
/// Only self-hosted nodes currently offering anonymous relaying or STUN qualify;
/// explicit owner opt-out (`Disabled`) and authority-managed official nodes stay
/// outside the community peer pool.
pub const fn offers_community_service(
    has_authority: bool,
    relay_service: bool,
    stun_service: bool,
    public_relay: PublicRelay,
) -> bool {
    !has_authority
        && !matches!(public_relay, PublicRelay::Disabled)
        && ((matches!(public_relay, PublicRelay::Enabled { anonymous: true }) && relay_service)
            || stun_service)
}

#[derive(Clone, Debug, Eq, PartialEq, Serialize, Deserialize)]
pub struct Envelope {
    pub version: u8,
    pub descriptor: String,
    pub signature: String,
}

#[derive(Clone, Copy, Debug, Eq, PartialEq, Serialize, Deserialize)]
pub struct Services {
    pub relay: bool,
    pub stun: bool,
}

#[derive(Clone, Debug, Default, Eq, PartialEq, Serialize, Deserialize)]
pub struct Authority {
    #[serde(default)]
    pub url: String,
    #[serde(default)]
    pub issuer: String,
}

fn null_as_empty<'de, D: Deserializer<'de>>(deserializer: D) -> Result<String, D::Error> {
    Ok(Option::<String>::deserialize(deserializer)?.unwrap_or_default())
}

#[derive(Deserialize)]
struct Payload {
    version: u8,
    platform: String,
    node_id: String,
    node_key: String,
    relay_endpoint: String,
    services: Services,
    public_relay: PublicRelay,
    stun: Vec<String>,
    #[serde(default)]
    authority: Option<Authority>,
    #[serde(default, deserialize_with = "null_as_empty")]
    zone: String,
    #[serde(default, deserialize_with = "null_as_empty")]
    region: String,
    #[serde(default, deserialize_with = "null_as_empty")]
    provider: String,
    #[serde(default, deserialize_with = "null_as_empty")]
    operator: String,
    #[serde(default)]
    public_capacity_bytes_per_second: Option<u64>,
    issued_at: u64,
    expires_at: u64,
}

#[derive(Clone, Debug, Eq, PartialEq)]
pub struct VerifiedDescriptor {
    pub node_id: String,
    pub node_key: String,
    pub key_bytes: [u8; 32],
    pub relay_endpoint: String,
    pub services: Services,
    pub public_relay: PublicRelay,
    pub stun: Vec<String>,
    pub authority: Option<Authority>,
    pub zone: String,
    pub region: String,
    pub provider: String,
    pub operator: String,
    pub public_capacity_bytes_per_second: Option<u64>,
    pub issued_at: u64,
    pub expires_at: u64,
}

impl VerifiedDescriptor {
    pub const fn offers_community_service(&self) -> bool {
        offers_community_service(
            self.authority.is_some(),
            self.services.relay,
            self.services.stun,
            self.public_relay,
        )
    }
}

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum VerificationError {
    OversizedEnvelope,
    UnsupportedEnvelopeVersion(u8),
    InvalidSignatureWidth,
    InvalidPayloadEncoding,
    InvalidPayloadJson,
    InvalidNodeKey,
    InvalidSignature,
    UnsupportedPayloadVersion(u8),
    UnsupportedPlatform,
    NodeIdMismatch,
    Expired { expires_at: u64, now: u64 },
    IssuedInFuture { issued_at: u64, now: u64 },
    LifetimeOutOfBounds { issued_at: u64, expires_at: u64 },
    ServiceInvariant(InvariantError),
}

impl VerificationError {
    pub const fn reason(self) -> &'static str {
        match self {
            Self::OversizedEnvelope
            | Self::UnsupportedEnvelopeVersion(_)
            | Self::InvalidSignatureWidth => "invalid_envelope",
            Self::InvalidPayloadEncoding => "invalid_payload_encoding",
            Self::InvalidPayloadJson => "invalid_payload_json",
            Self::InvalidNodeKey => "invalid_node_key",
            Self::InvalidSignature => "invalid_signature",
            Self::UnsupportedPayloadVersion(_) | Self::UnsupportedPlatform => {
                "unsupported_descriptor"
            }
            Self::NodeIdMismatch => "node_id_mismatch",
            Self::Expired { .. }
            | Self::IssuedInFuture { .. }
            | Self::LifetimeOutOfBounds { .. } => "descriptor_lifetime",
            Self::ServiceInvariant(_) => "service_invariant",
        }
    }
}

impl fmt::Display for VerificationError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::OversizedEnvelope => {
                write!(f, "descriptor exceeds {MAX_DESCRIPTOR_BYTES} bytes")
            }
            Self::UnsupportedEnvelopeVersion(version) => {
                write!(f, "unsupported descriptor envelope version {version}")
            }
            Self::InvalidSignatureWidth => f.write_str("invalid descriptor signature width"),
            Self::InvalidPayloadEncoding => f.write_str("invalid descriptor base64 payload"),
            Self::InvalidPayloadJson => f.write_str("malformed descriptor payload JSON"),
            Self::InvalidNodeKey => f.write_str("invalid or noncanonical node_key"),
            Self::InvalidSignature => f.write_str("descriptor signature verification failed"),
            Self::UnsupportedPayloadVersion(version) => {
                write!(f, "unsupported descriptor payload version {version}")
            }
            Self::UnsupportedPlatform => f.write_str("unsupported node platform"),
            Self::NodeIdMismatch => f.write_str("descriptor node_id does not match node_key"),
            Self::Expired { expires_at, now } => {
                write!(f, "descriptor expired at {expires_at} (now {now})")
            }
            Self::IssuedInFuture { issued_at, now } => {
                write!(
                    f,
                    "descriptor issued_at {issued_at} exceeds allowed clock skew (now {now})"
                )
            }
            Self::LifetimeOutOfBounds {
                issued_at,
                expires_at,
            } => {
                write!(
                    f,
                    "descriptor lifetime {issued_at}..{expires_at} is out of bounds"
                )
            }
            Self::ServiceInvariant(error) => error.fmt(f),
        }
    }
}

impl core::error::Error for VerificationError {
    fn source(&self) -> Option<&(dyn core::error::Error + 'static)> {
        match self {
            Self::ServiceInvariant(error) => Some(error),
            _ => None,
        }
    }
}

/// Decodes a canonical unpadded base64url Ed25519 public key, rejecting all-zero keys.
pub fn decode_public_key(raw: &str) -> Option<[u8; 32]> {
    let key: [u8; 32] = B64.decode(raw).ok()?.try_into().ok()?;
    (key != [0; 32] && B64.encode(key) == raw).then_some(key)
}

/// Derives the canonical base64url `node_id` from a 32-byte Ed25519 public key.
pub fn node_identity(key: &[u8; 32]) -> String {
    B64.encode(
        Sha256::new()
            .chain_update(NODE_IDENTITY_DOMAIN)
            .chain_update(key)
            .finalize(),
    )
}

fn verify_signature(
    key_bytes: &[u8; 32],
    domain: &[u8],
    payload: &[u8],
    signature_b64: &str,
) -> Result<(), VerificationError> {
    let raw_sig = B64
        .decode(signature_b64)
        .map_err(|_| VerificationError::InvalidSignature)?;
    let key = VerifyingKey::from_bytes(key_bytes).map_err(|_| VerificationError::InvalidNodeKey)?;
    trust::verify_detached(domain, payload, &raw_sig, &key)
        .map_err(|_| VerificationError::InvalidSignature)
}

const fn validate_freshness(
    issued_at: u64,
    expires_at: u64,
    purpose: Purpose,
    now: u64,
) -> Result<(), VerificationError> {
    if expires_at <= now {
        return Err(VerificationError::Expired { expires_at, now });
    }
    if issued_at > now.saturating_add(trust::CLOCK_SKEW) {
        return Err(VerificationError::IssuedInFuture { issued_at, now });
    }
    if expires_at <= issued_at || expires_at - issued_at > purpose.lifetime() {
        return Err(VerificationError::LifetimeOutOfBounds {
            issued_at,
            expires_at,
        });
    }
    Ok(())
}

impl Envelope {
    /// Exact compact JSON wire size for a `DESCRIPTOR_VERSION` envelope whose
    /// base64url fields contain no JSON-escaped characters.
    pub const fn encoded_len(&self) -> usize {
        ENVELOPE_JSON_FRAMING
            .saturating_add(self.descriptor.len())
            .saturating_add(self.signature.len())
    }

    /// Verifies the signed descriptor envelope for `purpose` at Unix timestamp `now`.
    ///
    /// # Errors
    /// Rejects oversized envelopes, invalid signatures, mismatched identities,
    /// expired or skewed lifetimes, and inconsistent service declarations.
    pub fn verify(
        &self,
        purpose: Purpose,
        now: u64,
    ) -> Result<VerifiedDescriptor, VerificationError> {
        self.verify_with_payload(purpose, now)
            .map(|(descriptor, _)| descriptor)
    }

    /// Returns the original signed bytes alongside the validated discovery fields.
    /// Observers can decode optional hints without making them admission criteria.
    ///
    /// # Errors
    /// Enforces the same checks as [`Self::verify`].
    pub fn verify_with_payload(
        &self,
        purpose: Purpose,
        now: u64,
    ) -> Result<(VerifiedDescriptor, Vec<u8>), VerificationError> {
        if self.version != DESCRIPTOR_VERSION {
            return Err(VerificationError::UnsupportedEnvelopeVersion(self.version));
        }
        if self.encoded_len() > MAX_DESCRIPTOR_BYTES {
            return Err(VerificationError::OversizedEnvelope);
        }
        if self.signature.len() != SIGNATURE_B64_LEN {
            return Err(VerificationError::InvalidSignatureWidth);
        }
        let payload_bytes = B64
            .decode(&self.descriptor)
            .map_err(|_| VerificationError::InvalidPayloadEncoding)?;
        let payload: Payload = serde_json::from_slice(&payload_bytes)
            .map_err(|_| VerificationError::InvalidPayloadJson)?;
        let key_bytes =
            decode_public_key(&payload.node_key).ok_or(VerificationError::InvalidNodeKey)?;
        verify_signature(
            &key_bytes,
            purpose.domain(),
            &payload_bytes,
            &self.signature,
        )?;
        if payload.version != DESCRIPTOR_VERSION {
            return Err(VerificationError::UnsupportedPayloadVersion(
                payload.version,
            ));
        }
        if payload.platform != NODE_PLATFORM_NATIVE {
            return Err(VerificationError::UnsupportedPlatform);
        }
        if payload.node_id != node_identity(&key_bytes) {
            return Err(VerificationError::NodeIdMismatch);
        }
        validate_freshness(payload.issued_at, payload.expires_at, purpose, now)?;
        validate_service_invariants(
            payload.services.relay,
            payload.services.stun,
            payload.stun.len(),
            payload.public_relay,
        )
        .map_err(VerificationError::ServiceInvariant)?;
        let descriptor = VerifiedDescriptor {
            node_id: payload.node_id,
            node_key: payload.node_key,
            key_bytes,
            relay_endpoint: payload.relay_endpoint,
            services: payload.services,
            public_relay: payload.public_relay,
            stun: payload.stun,
            authority: payload.authority,
            zone: payload.zone,
            region: payload.region,
            provider: payload.provider,
            operator: payload.operator,
            public_capacity_bytes_per_second: payload.public_capacity_bytes_per_second,
            issued_at: payload.issued_at,
            expires_at: payload.expires_at,
        };
        Ok((descriptor, payload_bytes))
    }
}

#[cfg(test)]
#[path = "descriptor_tests.rs"]
mod tests;
