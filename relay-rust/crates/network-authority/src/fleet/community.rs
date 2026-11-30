//! Stateless verification and aggregation of community gossip peer samples.
//!
//! Official nodes only observe community peers through bounded Gossip exchange;
//! this module never imports community descriptors into directory trust or storage.
use super::{
    NodeState,
    descriptor::MAX_DESCRIPTOR,
    endpoints::{community_relay_base, public_origin, stun_host},
    signature::verify_bytes,
    topology::{Role, public_key},
};
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD as B64};
use serde::{Deserialize, Serialize};
use sha2::{Digest, Sha256};
use std::{
    cmp::Reverse,
    collections::{BTreeMap, BTreeSet},
};
use windshare_relay_access::{
    descriptor::{
        DESCRIPTOR_VERSION, NODE_IDENTITY_DOMAIN, NODE_PLATFORM_NATIVE, PublicRelay, Purpose,
        offers_community_service, validate_service_invariants,
    },
    trust,
};

/// Upper bound on official seeds queried per on-demand console sample to stay well
/// within Cloudflare Workers' per-invocation subrequest limit.
pub const MAX_SEED_QUERIES: usize = 12;
pub const MAX_SAMPLE_PEERS: usize = 8;
pub const MAX_SAMPLE_BYTES: usize = MAX_SAMPLE_PEERS * (MAX_DESCRIPTOR + 1) + 2;
pub const DISCOVERY_PEERS_PATH: &str = "/discovery/v1/peers";

const BYTES_PER_MBPS: u64 = 125_000;
const MAX_HINT_BYTES: usize = 64;
const SIGNATURE_B64_LEN: usize = 86;
const ENVELOPE_JSON_FRAMING: usize = r#"{"version":2,"descriptor":"","signature":""}"#.len();

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct SeedCandidate {
    pub alias: String,
    pub relay: String,
    pub state: NodeState,
    pub reporting: bool,
    pub report_stale: bool,
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct SeedTarget {
    pub alias: String,
    pub relay: String,
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub enum SeedFetchOutcome {
    Ok(Vec<u8>),
    Unreachable,
    InvalidResponse,
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct SeedSample {
    pub seed: SeedTarget,
    pub outcome: SeedFetchOutcome,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize)]
#[serde(rename_all = "snake_case")]
pub enum SeedStatus {
    Ok,
    Unreachable,
    InvalidResponse,
}

#[derive(Clone, Debug, PartialEq, Eq, Serialize)]
pub struct SeedObservation {
    pub alias: String,
    pub relay: String,
    pub status: SeedStatus,
    pub sample_count: usize,
    pub valid_count: usize,
    pub rejected_count: usize,
}

#[derive(Clone, Debug, PartialEq, Eq, Serialize)]
pub struct ObservedPeer {
    pub node_key: String,
    pub relay: String,
    pub ip_literal: bool,
    pub roles: Vec<Role>,
    pub stun: Vec<String>,
    pub public_relay: PublicRelay,
    pub capacity_mbps: Option<u32>,
    pub zone: Option<String>,
    pub region: Option<String>,
    pub provider: Option<String>,
    pub operator: Option<String>,
    pub issued_at: u64,
    pub expires_at: u64,
    pub observed_by: Vec<String>,
}

#[derive(Clone, Debug, PartialEq, Eq, Serialize)]
pub struct CommunitySnapshot {
    pub sampled_at: u64,
    pub total_seed_count: usize,
    pub seeds: Vec<SeedObservation>,
    pub peers: Vec<ObservedPeer>,
}

#[derive(Deserialize)]
struct Envelope {
    version: u8,
    descriptor: String,
    signature: String,
}

#[derive(Deserialize)]
struct Services {
    relay: bool,
    stun: bool,
}

#[derive(Deserialize)]
struct GossipPayload {
    version: u8,
    platform: String,
    node_id: String,
    node_key: String,
    relay_endpoint: String,
    services: Services,
    public_relay: PublicRelay,
    stun: Vec<String>,
    #[serde(default)]
    authority: Option<serde_json::Value>,
    #[serde(default)]
    zone: String,
    #[serde(default)]
    region: String,
    #[serde(default)]
    provider: String,
    #[serde(default)]
    operator: String,
    #[serde(default)]
    public_capacity_bytes_per_second: Option<u64>,
    issued_at: u64,
    expires_at: u64,
}

const fn seed_health_rank(candidate: &SeedCandidate) -> u8 {
    if candidate.reporting && !candidate.report_stale {
        0
    } else if !candidate.reporting {
        1
    } else {
        2
    }
}

const fn seed_state_rank(state: NodeState) -> u8 {
    match state {
        NodeState::Active => 0,
        NodeState::Canary => 1,
        NodeState::Draining => 2,
        NodeState::Disabled => 3,
    }
}

/// Chooses up to `MAX_SEED_QUERIES` non-disabled official nodes as Gossip seeds,
/// preferring fresh-heartbeat Active nodes, and returns `(selected, total_eligible)`.
pub fn select_seeds(candidates: &[SeedCandidate]) -> (Vec<SeedTarget>, usize) {
    let mut ranked: Vec<(&SeedCandidate, String)> = Vec::new();
    let mut seen_relays = BTreeSet::new();
    for candidate in candidates {
        if candidate.state == NodeState::Disabled {
            continue;
        }
        let Ok(relay) = public_origin(&candidate.relay) else {
            continue;
        };
        if seen_relays.insert(relay.clone()) {
            ranked.push((candidate, relay));
        }
    }
    ranked.sort_by(|(left, _), (right, _)| {
        seed_health_rank(left)
            .cmp(&seed_health_rank(right))
            .then_with(|| seed_state_rank(left.state).cmp(&seed_state_rank(right.state)))
            .then_with(|| left.alias.cmp(&right.alias))
    });
    let total = ranked.len();
    let selected = ranked
        .into_iter()
        .take(MAX_SEED_QUERIES)
        .map(|(candidate, relay)| SeedTarget {
            alias: candidate.alias.clone(),
            relay,
        })
        .collect();
    (selected, total)
}

fn clean_hint(raw: &str) -> Option<String> {
    let trimmed = raw.trim();
    if trimmed.is_empty() || trimmed.len() > MAX_HINT_BYTES || trimmed.chars().any(char::is_control)
    {
        return None;
    }
    Some(trimmed.to_owned())
}

fn validate_stun_list(
    expected_host: &str,
    stun_urls: &[String],
) -> Result<Vec<String>, &'static str> {
    let mut validated = Vec::with_capacity(stun_urls.len());
    for address in stun_urls {
        let host = stun_host(address).map_err(|_| "malformed_stun")?;
        if host != expected_host {
            return Err("stun_host_mismatch");
        }
        if validated.contains(address) {
            return Err("duplicate_stun");
        }
        validated.push(address.clone());
    }
    Ok(validated)
}

fn decode_verified_payload(envelope: &Envelope) -> Result<GossipPayload, &'static str> {
    let approx_len = ENVELOPE_JSON_FRAMING
        .saturating_add(envelope.descriptor.len())
        .saturating_add(envelope.signature.len());
    if envelope.version != DESCRIPTOR_VERSION
        || approx_len > MAX_DESCRIPTOR
        || envelope.signature.len() != SIGNATURE_B64_LEN
    {
        return Err("invalid_envelope");
    }
    let payload_bytes = B64
        .decode(&envelope.descriptor)
        .map_err(|_| "invalid_payload_encoding")?;
    let payload: GossipPayload =
        serde_json::from_slice(&payload_bytes).map_err(|_| "invalid_payload_json")?;
    let key = public_key(&payload.node_key).map_err(|_| "invalid_node_key")?;
    if B64.encode(key) != payload.node_key {
        return Err("noncanonical_node_key");
    }
    verify_bytes(
        &payload.node_key,
        Purpose::Gossip.domain(),
        &payload_bytes,
        &envelope.signature,
    )
    .map_err(|_| "invalid_signature")?;
    if payload.version != DESCRIPTOR_VERSION || payload.platform != NODE_PLATFORM_NATIVE {
        return Err("unsupported_descriptor");
    }
    let expected_node_id = B64.encode(
        Sha256::new()
            .chain_update(NODE_IDENTITY_DOMAIN)
            .chain_update(key)
            .finalize(),
    );
    if payload.node_id != expected_node_id {
        return Err("node_id_mismatch");
    }
    Ok(payload)
}

fn inspect_envelope(envelope: &Envelope, now: u64) -> Result<ObservedPeer, &'static str> {
    let payload = decode_verified_payload(envelope)?;
    if payload.issued_at > now.saturating_add(trust::CLOCK_SKEW)
        || payload.expires_at <= now
        || payload.expires_at <= payload.issued_at
        || payload.expires_at - payload.issued_at > Purpose::Gossip.lifetime()
    {
        return Err("descriptor_lifetime");
    }
    if !offers_community_service(
        payload.authority.is_some(),
        payload.services.relay,
        payload.services.stun,
        payload.public_relay,
    ) {
        return Err("not_community_service");
    }
    validate_service_invariants(
        payload.services.relay,
        payload.services.stun,
        payload.stun.len(),
        payload.public_relay,
    )
    .map_err(|_| "service_invariant")?;
    let (relay, host, ip_literal) =
        community_relay_base(&payload.relay_endpoint).map_err(|_| "invalid_relay_endpoint")?;
    let stun = if payload.services.stun {
        validate_stun_list(&host, &payload.stun)?
    } else {
        Vec::new()
    };
    let mut roles = Vec::new();
    if payload.services.relay {
        roles.push(Role::Relay);
    }
    if payload.services.stun {
        roles.push(Role::Stun);
    }
    let capacity_mbps = payload
        .public_capacity_bytes_per_second
        .filter(|&bytes| bytes > 0)
        .and_then(|bytes| u32::try_from(bytes.div_ceil(BYTES_PER_MBPS)).ok());
    Ok(ObservedPeer {
        node_key: payload.node_key,
        relay,
        ip_literal,
        roles,
        stun,
        public_relay: payload.public_relay,
        capacity_mbps,
        zone: clean_hint(&payload.zone),
        region: clean_hint(&payload.region),
        provider: clean_hint(&payload.provider),
        operator: clean_hint(&payload.operator),
        issued_at: payload.issued_at,
        expires_at: payload.expires_at,
        observed_by: Vec::new(),
    })
}

fn merge_peer(peers: &mut BTreeMap<String, ObservedPeer>, mut incoming: ObservedPeer, seed: &str) {
    match peers.get_mut(&incoming.relay) {
        None => {
            incoming.observed_by.push(seed.to_owned());
            peers.insert(incoming.relay.clone(), incoming);
        }
        Some(existing) if existing.node_key == incoming.node_key => {
            let mut observers = std::mem::take(&mut existing.observed_by);
            if !observers.iter().any(|alias| alias == seed) {
                observers.push(seed.to_owned());
                observers.sort();
            }
            if (incoming.issued_at, incoming.expires_at) > (existing.issued_at, existing.expires_at)
            {
                incoming.observed_by = observers;
                *existing = incoming;
            } else {
                existing.observed_by = observers;
            }
        }
        Some(existing) => {
            if (incoming.issued_at, incoming.expires_at, &incoming.node_key)
                > (existing.issued_at, existing.expires_at, &existing.node_key)
            {
                incoming.observed_by.push(seed.to_owned());
                *existing = incoming;
            }
        }
    }
}

fn accepts_anonymous_relay(peer: &ObservedPeer) -> bool {
    peer.roles.contains(&Role::Relay)
        && matches!(peer.public_relay, PublicRelay::Enabled { anonymous: true })
}

const fn failed_seed(alias: String, relay: String, status: SeedStatus) -> SeedObservation {
    SeedObservation {
        alias,
        relay,
        status,
        sample_count: 0,
        valid_count: 0,
        rejected_count: 0,
    }
}

fn evaluate_seed_payload(
    alias: String,
    relay: String,
    bytes: &[u8],
    now: u64,
    merged: &mut BTreeMap<String, ObservedPeer>,
) -> SeedObservation {
    if bytes.len() > MAX_SAMPLE_BYTES {
        return failed_seed(alias, relay, SeedStatus::InvalidResponse);
    }
    let Ok(envelopes) = serde_json::from_slice::<Vec<Envelope>>(bytes) else {
        return failed_seed(alias, relay, SeedStatus::InvalidResponse);
    };
    if envelopes.len() > MAX_SAMPLE_PEERS {
        let count = envelopes.len();
        return SeedObservation {
            alias,
            relay,
            status: SeedStatus::InvalidResponse,
            sample_count: count,
            valid_count: 0,
            rejected_count: count,
        };
    }
    let sample_count = envelopes.len();
    let mut valid_count = 0;
    let mut rejected_count = 0;
    for envelope in &envelopes {
        match inspect_envelope(envelope, now) {
            Ok(peer) => {
                valid_count += 1;
                merge_peer(merged, peer, &alias);
            }
            Err(reason) => {
                rejected_count += 1;
                tracing::debug!(
                    event = "community_descriptor_rejected",
                    seed = %alias,
                    reason
                );
            }
        }
    }
    SeedObservation {
        alias,
        relay,
        status: SeedStatus::Ok,
        sample_count,
        valid_count,
        rejected_count,
    }
}

/// Verifies and merges bounded Gossip peer samples gathered from official seeds.
pub fn aggregate(samples: Vec<SeedSample>, total_seed_count: usize, now: u64) -> CommunitySnapshot {
    let mut seeds = Vec::with_capacity(samples.len());
    let mut merged: BTreeMap<String, ObservedPeer> = BTreeMap::new();
    for sample in samples {
        let SeedTarget { alias, relay } = sample.seed;
        let observation = match sample.outcome {
            SeedFetchOutcome::Unreachable => failed_seed(alias, relay, SeedStatus::Unreachable),
            SeedFetchOutcome::InvalidResponse => {
                failed_seed(alias, relay, SeedStatus::InvalidResponse)
            }
            SeedFetchOutcome::Ok(bytes) => {
                evaluate_seed_payload(alias, relay, &bytes, now, &mut merged)
            }
        };
        seeds.push(observation);
    }
    let mut peers: Vec<ObservedPeer> = merged.into_values().collect();
    peers.sort_by(|left, right| {
        (!accepts_anonymous_relay(left))
            .cmp(&(!accepts_anonymous_relay(right)))
            .then_with(|| Reverse(left.observed_by.len()).cmp(&Reverse(right.observed_by.len())))
            .then_with(|| {
                Reverse(left.capacity_mbps.unwrap_or(0))
                    .cmp(&Reverse(right.capacity_mbps.unwrap_or(0)))
            })
            .then_with(|| left.relay.cmp(&right.relay))
    });
    CommunitySnapshot {
        sampled_at: now,
        total_seed_count,
        seeds,
        peers,
    }
}

#[cfg(test)]
#[path = "community_tests.rs"]
mod tests;
