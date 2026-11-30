use super::topology::{Role, public_origin, stun_host};
use crate::{DiscoveryFailure, Zone};
use serde::{Deserialize, Serialize};
use std::fmt;
use windshare_relay_access::descriptor::{
    Authority, Envelope, MAX_DESCRIPTOR_BYTES, Purpose, VerificationError, VerifiedDescriptor,
};

pub const MAX_DESCRIPTOR: usize = MAX_DESCRIPTOR_BYTES;
const BYTES_PER_MBPS: u64 = 125_000;

#[derive(Debug, PartialEq, Eq)]
pub struct DescriptorError {
    pub failure: DiscoveryFailure,
    pub detail: String,
}
impl DescriptorError {
    fn new(failure: DiscoveryFailure, detail: impl Into<String>) -> Self {
        Self {
            failure,
            detail: detail.into(),
        }
    }

    fn invalid(detail: impl Into<String>) -> Self {
        Self::new(DiscoveryFailure::InvalidDescriptor, detail)
    }

    fn expired(detail: impl Into<String>) -> Self {
        Self::new(DiscoveryFailure::DescriptorExpired, detail)
    }

    fn mismatch(detail: impl Into<String>) -> Self {
        Self::new(DiscoveryFailure::DescriptorMismatch, detail)
    }
}
impl fmt::Display for DescriptorError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str(&self.detail)
    }
}
impl std::error::Error for DescriptorError {}

#[derive(Debug, Serialize, Deserialize)]
pub struct Discovery {
    pub node_key: String,
    pub relay: String,
    pub roles: Vec<Role>,
    pub stun: Vec<String>,
    pub zone: Zone,
    pub region: String,
    pub capacity_mbps: Option<u32>,
}

fn map_verification_error(error: VerificationError) -> DescriptorError {
    match error {
        VerificationError::Expired { .. }
        | VerificationError::IssuedInFuture { .. }
        | VerificationError::LifetimeOutOfBounds { .. } => {
            DescriptorError::expired(error.to_string())
        }
        VerificationError::NodeIdMismatch | VerificationError::ServiceInvariant(_) => {
            DescriptorError::mismatch(error.to_string())
        }
        VerificationError::OversizedEnvelope
        | VerificationError::UnsupportedEnvelopeVersion(_)
        | VerificationError::InvalidSignatureWidth
        | VerificationError::InvalidPayloadEncoding
        | VerificationError::InvalidPayloadJson
        | VerificationError::InvalidNodeKey
        | VerificationError::InvalidSignature
        | VerificationError::UnsupportedPayloadVersion(_)
        | VerificationError::UnsupportedPlatform => DescriptorError::invalid(error.to_string()),
    }
}

fn decode_verified(bytes: &[u8], now: u64) -> Result<VerifiedDescriptor, DescriptorError> {
    if bytes.len() > MAX_DESCRIPTOR {
        return Err(DescriptorError::invalid(format!(
            "descriptor exceeds {MAX_DESCRIPTOR} bytes"
        )));
    }
    let envelope: Envelope = serde_json::from_slice(bytes)
        .map_err(|error| DescriptorError::invalid(format!("malformed descriptor JSON: {error}")))?;
    envelope
        .verify(Purpose::Live, now)
        .map_err(map_verification_error)
}

fn validate_endpoint(origin: &str, value: &VerifiedDescriptor) -> Result<(), DescriptorError> {
    let host = origin
        .strip_prefix("https://")
        .ok_or_else(|| DescriptorError::new(DiscoveryFailure::InvalidUrl, "non-HTTPS origin"))?;
    let expected_endpoint = format!("wss://{host}/v2/ws");
    if value.relay_endpoint != expected_endpoint {
        return Err(DescriptorError::mismatch(format!(
            "descriptor relay_endpoint '{}' does not match expected '{expected_endpoint}'",
            value.relay_endpoint
        )));
    }
    Ok(())
}

fn validate_services(
    origin: &str,
    value: &VerifiedDescriptor,
) -> Result<(Vec<Role>, Vec<String>), DescriptorError> {
    let mut roles = Vec::new();
    if value.services.relay {
        roles.push(Role::Relay);
    }
    if value.services.stun {
        roles.push(Role::Stun);
    }
    if roles.is_empty() {
        return Err(DescriptorError::mismatch(
            "descriptor advertises neither relay nor STUN service",
        ));
    }
    let mut stun = Vec::new();
    if value.services.stun {
        let url = url::Url::parse(origin).map_err(|error| {
            DescriptorError::new(DiscoveryFailure::InvalidUrl, error.to_string())
        })?;
        for address in &value.stun {
            let host = stun_host(address).map_err(|_| {
                DescriptorError::mismatch(format!("malformed descriptor STUN URL '{address}'"))
            })?;
            if Some(host.as_str()) != url.host_str() {
                return Err(DescriptorError::mismatch(format!(
                    "descriptor STUN host '{host}' does not match origin host"
                )));
            }
            if stun.contains(address) {
                return Err(DescriptorError::mismatch(format!(
                    "descriptor contains duplicate STUN URL '{address}'"
                )));
            }
            stun.push(address.clone());
        }
    }
    Ok((roles, stun))
}

fn authority_origin(raw: &str) -> Option<String> {
    if raw.trim_matches(|c: char| c.is_whitespace() || c == '\u{feff}') != raw
        || raw.bytes().any(|byte| byte.is_ascii_control())
        || raw.contains(['?', '#', '\\', '@'])
    {
        return None;
    }
    let url = url::Url::parse(raw).ok()?;
    if !matches!(url.scheme(), "https" | "http")
        || url.host().is_none()
        || !url.username().is_empty()
        || url.password().is_some()
        || url.query().is_some()
        || url.fragment().is_some()
        || url.port() == Some(0)
        || url.path() != "/"
    {
        return None;
    }
    // Reject dot segments and extra slashes that `url::Url::parse` folds to `/`.
    let after_scheme = raw.split_once("://")?.1;
    if after_scheme
        .split_once('/')
        .is_some_and(|(_, path)| !path.is_empty())
    {
        return None;
    }
    Some(url.origin().ascii_serialization())
}

fn matches_authority(
    authority: Option<&Authority>,
    issuer: &str,
    authority_origins: &[&str],
) -> bool {
    let Some(authority) = authority else {
        return false;
    };
    if authority.issuer != issuer {
        return false;
    }
    let Some(actual) = authority_origin(&authority.url) else {
        return false;
    };
    authority_origins
        .iter()
        .filter_map(|origin| authority_origin(origin))
        .any(|expected| expected == actual)
}

/// # Errors
/// Rejects invalid or stale signatures, mismatched endpoint identities and unusable service settings.
pub fn inspect(
    origin: &str,
    bytes: &[u8],
    now: u64,
    issuer: &str,
    authority_origins: &[&str],
) -> Result<Discovery, DescriptorError> {
    let origin = public_origin(origin)
        .map_err(|_| DescriptorError::new(DiscoveryFailure::InvalidUrl, "invalid public origin"))?;
    let value = decode_verified(bytes, now)?;
    let zone = match value.zone.as_str() {
        "global" => Zone::Global,
        "cn" => Zone::Cn,
        _ => return Err(DescriptorError::invalid("unsupported descriptor zone")),
    };
    if value.region.trim().is_empty() {
        return Err(DescriptorError::invalid("missing descriptor region"));
    }
    validate_endpoint(&origin, &value)?;
    if !matches_authority(value.authority.as_ref(), issuer, authority_origins) {
        return Err(DescriptorError::new(
            DiscoveryFailure::AuthorityMismatch,
            "node authority issuer or URL does not match this authority",
        ));
    }
    let (roles, stun) = validate_services(&origin, &value)?;
    let capacity_mbps = value
        .public_capacity_bytes_per_second
        .filter(|&bytes| bytes > 0)
        .and_then(|n| u32::try_from(n.div_ceil(BYTES_PER_MBPS)).ok());
    Ok(Discovery {
        node_key: value.node_key,
        relay: origin,
        roles,
        stun,
        zone,
        region: value.region,
        capacity_mbps,
    })
}

#[cfg(test)]
#[path = "descriptor_tests.rs"]
mod tests;
