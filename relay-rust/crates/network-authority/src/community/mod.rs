//! Stateless verification and aggregation of community Gossip peer samples.
//!
//! Official nodes only observe community peers through bounded Gossip exchange;
//! this module stays outside fleet directory trust and never writes authority storage.
pub use crate::nodes::{SeedCandidate, SeedHeartbeat};
use crate::{
    endpoints::{community_relay_base, public_origin, stun_host},
    fleet::{NodeState, topology::Role},
};
use serde::{Deserialize, Serialize};
use sha2::{Digest, Sha256};
use std::{
    cmp::Reverse,
    collections::{BTreeMap, BTreeSet},
};
use windshare_relay_access::{
    build::PublicVersion,
    descriptor::{
        Envelope, MAX_DESCRIPTOR_BYTES, PublicRelay, Purpose, VerificationError, json_array_bound,
    },
};

/// Upper bound on official seeds queried per on-demand console sample to stay well
/// within Cloudflare Workers' per-invocation subrequest limit.
pub const MAX_SEED_QUERIES: usize = 12;
pub const MAX_SAMPLE_PEERS: usize = 8;
pub const MAX_SAMPLE_BYTES: usize = json_array_bound(MAX_SAMPLE_PEERS);
pub const DISCOVERY_PEERS_PATH: &str = "/discovery/v1/peers";
/// Shorter timeout than official enrollment so a single unresponsive seed cannot
/// stall an interactive read-only console sample for a full 5 seconds.
pub const COMMUNITY_SAMPLE_TIMEOUT_MS: u32 = 3_000;
/// Tighter timeout for seeds whose authority heartbeat is already stale.
///
/// Caps the tail stall from a known-offline node while still recovering quickly
/// if only its authority-reporting link was disrupted.
pub const STALE_SEED_SAMPLE_TIMEOUT_MS: u32 = 1_000;

const BYTES_PER_MBPS: u64 = 125_000;
const MAX_HINT_BYTES: usize = 64;

pub const fn sample_timeout_ms(heartbeat: SeedHeartbeat) -> u32 {
    match heartbeat {
        SeedHeartbeat::Fresh | SeedHeartbeat::Unreported => COMMUNITY_SAMPLE_TIMEOUT_MS,
        SeedHeartbeat::Stale => STALE_SEED_SAMPLE_TIMEOUT_MS,
    }
}

const fn heartbeat_rank(heartbeat: SeedHeartbeat) -> u8 {
    match heartbeat {
        SeedHeartbeat::Fresh => 0,
        SeedHeartbeat::Unreported => 1,
        SeedHeartbeat::Stale => 2,
    }
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct SeedTarget {
    pub alias: String,
    pub relay: String,
    pub heartbeat: SeedHeartbeat,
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
    pub status: SeedStatus,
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
    #[serde(skip_serializing_if = "Option::is_none")]
    pub software_version: Option<PublicVersion>,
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

const fn seed_state_rank(state: NodeState) -> u8 {
    match state {
        NodeState::Active => 0,
        NodeState::Canary => 1,
        NodeState::Draining => 2,
        NodeState::Disabled => 3,
    }
}

fn tie_break_key(sample_seed: u64, alias: &str) -> [u8; 8] {
    let digest = Sha256::new()
        .chain_update(sample_seed.to_le_bytes())
        .chain_update(alias.as_bytes())
        .finalize();
    let mut key = [0u8; 8];
    key.copy_from_slice(&digest[..8]);
    key
}

/// Chooses up to `MAX_SEED_QUERIES` non-disabled official nodes as Gossip seeds,
/// preferring fresh-heartbeat Active nodes, and returns `(selected, total_eligible)`.
///
/// Within identical health/state tiers, `sample_seed` spreads selection across the
/// full fleet so repeated resamples cover fleets larger than `MAX_SEED_QUERIES`.
pub fn select_seeds(candidates: &[SeedCandidate], sample_seed: u64) -> (Vec<SeedTarget>, usize) {
    let mut ranked: Vec<(&SeedCandidate, String, [u8; 8])> = candidates
        .iter()
        .filter(|candidate| candidate.state != NodeState::Disabled)
        .filter_map(|candidate| {
            let relay = public_origin(&candidate.relay).ok()?;
            let tie = tie_break_key(sample_seed, &candidate.alias);
            Some((candidate, relay, tie))
        })
        .collect();
    ranked.sort_by(|(left, _, left_tie), (right, _, right_tie)| {
        heartbeat_rank(left.heartbeat)
            .cmp(&heartbeat_rank(right.heartbeat))
            .then_with(|| seed_state_rank(left.state).cmp(&seed_state_rank(right.state)))
            .then_with(|| left_tie.cmp(right_tie))
            .then_with(|| left.alias.cmp(&right.alias))
    });
    let mut seen_relays = BTreeSet::new();
    let unique: Vec<SeedTarget> = ranked
        .into_iter()
        .filter(|(_, relay, _)| seen_relays.insert(relay.clone()))
        .map(|(candidate, relay, _)| SeedTarget {
            alias: candidate.alias.clone(),
            relay,
            heartbeat: candidate.heartbeat,
        })
        .collect();
    let total = unique.len();
    let mut selected: Vec<SeedTarget> = unique.into_iter().take(MAX_SEED_QUERIES).collect();
    // Present selected seeds in stable alias order in the UI even when sampled randomly.
    selected.sort_by(|left, right| left.alias.cmp(&right.alias));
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

fn reported_version(payload: &[u8], node_key: &str) -> Option<PublicVersion> {
    #[derive(Deserialize)]
    struct Hints {
        software_version: Option<PublicVersion>,
    }

    // Only the console needs this hint. A fork's unknown format must not
    // invalidate a reachable peer or inflate a seed's rejection count.
    let Ok(hints) = serde_json::from_slice::<Hints>(payload) else {
        tracing::debug!(
            event = "community_version_ignored",
            node_key,
            reason = "invalid_format"
        );
        return None;
    };
    hints.software_version
}

fn inspect_envelope(envelope: &Envelope, now: u64) -> Result<ObservedPeer, &'static str> {
    let (verified, payload) = envelope
        .verify_with_payload(Purpose::Gossip, now)
        .map_err(VerificationError::reason)?;
    if !verified.offers_community_service() {
        return Err("not_community_service");
    }
    let (relay, host, ip_literal) =
        community_relay_base(&verified.relay_endpoint).map_err(|_| "invalid_relay_endpoint")?;
    let stun = if verified.services.stun {
        validate_stun_list(&host, &verified.stun)?
    } else {
        Vec::new()
    };
    let mut roles = Vec::new();
    if verified.services.relay {
        roles.push(Role::Relay);
    }
    if verified.services.stun {
        roles.push(Role::Stun);
    }
    let capacity_mbps = verified
        .public_capacity_bytes_per_second
        .filter(|&bytes| bytes > 0)
        .and_then(|bytes| u32::try_from(bytes.div_ceil(BYTES_PER_MBPS)).ok());
    Ok(ObservedPeer {
        software_version: reported_version(&payload, &verified.node_key),
        node_key: verified.node_key,
        relay,
        ip_literal,
        roles,
        stun,
        public_relay: verified.public_relay,
        capacity_mbps,
        zone: clean_hint(&verified.zone),
        region: clean_hint(&verified.region),
        provider: clean_hint(&verified.provider),
        operator: clean_hint(&verified.operator),
        issued_at: verified.issued_at,
        expires_at: verified.expires_at,
        observed_by: Vec::new(),
    })
}

fn envelope_cache_key(envelope: &Envelope) -> [u8; 32] {
    Sha256::new()
        .chain_update([envelope.version])
        .chain_update(
            u64::try_from(envelope.descriptor.len())
                .unwrap_or(u64::MAX)
                .to_le_bytes(),
        )
        .chain_update(envelope.descriptor.as_bytes())
        .chain_update(
            u64::try_from(envelope.signature.len())
                .unwrap_or(u64::MAX)
                .to_le_bytes(),
        )
        .chain_update(envelope.signature.as_bytes())
        .finalize()
        .into()
}

/// Request-scoped memoization for identical signed Gossip envelopes returned by
/// multiple official seeds so `wasm32` Ed25519 verification runs once per distinct envelope.
#[derive(Default)]
struct VerificationCache {
    entries: BTreeMap<[u8; 32], Result<ObservedPeer, &'static str>>,
    verifications: usize,
    hits: usize,
}

impl VerificationCache {
    fn inspect(&mut self, envelope: &Envelope, now: u64) -> Result<ObservedPeer, &'static str> {
        if envelope.encoded_len() > MAX_DESCRIPTOR_BYTES {
            return Err(VerificationError::OversizedEnvelope.reason());
        }
        let key = envelope_cache_key(envelope);
        if let Some(cached) = self.entries.get(&key) {
            self.hits += 1;
            return cached.clone();
        }
        self.verifications += 1;
        let result = inspect_envelope(envelope, now);
        self.entries.insert(key, result.clone());
        result
    }
}

/// Deduplicates peers by cryptographic `node_key` identity, matching `wsrelay`'s peer book
/// so key rotations on a shared hostname remain visible without dropping seed observers.
fn merge_peer(peers: &mut BTreeMap<String, ObservedPeer>, mut incoming: ObservedPeer, seed: &str) {
    match peers.get_mut(&incoming.node_key) {
        None => {
            incoming.observed_by.push(seed.to_owned());
            peers.insert(incoming.node_key.clone(), incoming);
        }
        Some(existing) => {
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
    }
}

fn accepts_anonymous_relay(peer: &ObservedPeer) -> bool {
    peer.roles.contains(&Role::Relay)
        && matches!(peer.public_relay, PublicRelay::Enabled { anonymous: true })
}

const fn failed_seed(alias: String, status: SeedStatus) -> SeedObservation {
    SeedObservation {
        alias,
        status,
        valid_count: 0,
        rejected_count: 0,
    }
}

fn evaluate_seed_payload(
    alias: String,
    bytes: &[u8],
    now: u64,
    cache: &mut VerificationCache,
    merged: &mut BTreeMap<String, ObservedPeer>,
) -> SeedObservation {
    if bytes.len() > MAX_SAMPLE_BYTES {
        return failed_seed(alias, SeedStatus::InvalidResponse);
    }
    let Ok(envelopes) = serde_json::from_slice::<Vec<Envelope>>(bytes) else {
        return failed_seed(alias, SeedStatus::InvalidResponse);
    };
    if envelopes.len() > MAX_SAMPLE_PEERS {
        tracing::debug!(
            event = "community_sample_oversized",
            seed = %alias,
            count = envelopes.len()
        );
        return failed_seed(alias, SeedStatus::InvalidResponse);
    }
    let mut valid_count = 0;
    let mut rejected_count = 0;
    let mut seen_keys = BTreeSet::new();
    for envelope in &envelopes {
        match cache.inspect(envelope, now) {
            Ok(peer) => {
                if seen_keys.insert(peer.node_key.clone()) {
                    valid_count += 1;
                    merge_peer(merged, peer, &alias);
                } else {
                    rejected_count += 1;
                    tracing::debug!(
                        event = "community_descriptor_rejected",
                        seed = %alias,
                        reason = "duplicate_node_key"
                    );
                }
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
        status: SeedStatus::Ok,
        valid_count,
        rejected_count,
    }
}

fn aggregate_with_stats(
    samples: Vec<SeedSample>,
    total_seed_count: usize,
    now: u64,
) -> (CommunitySnapshot, usize, usize) {
    let mut seeds = Vec::with_capacity(samples.len());
    let mut merged: BTreeMap<String, ObservedPeer> = BTreeMap::new();
    let mut cache = VerificationCache::default();
    for sample in samples {
        let alias = sample.seed.alias;
        let observation = match sample.outcome {
            SeedFetchOutcome::Unreachable => failed_seed(alias, SeedStatus::Unreachable),
            SeedFetchOutcome::InvalidResponse => failed_seed(alias, SeedStatus::InvalidResponse),
            SeedFetchOutcome::Ok(bytes) => {
                evaluate_seed_payload(alias, &bytes, now, &mut cache, &mut merged)
            }
        };
        seeds.push(observation);
    }
    let mut peers: Vec<ObservedPeer> = merged.into_values().collect();
    // Rank by verified service availability and cross-seed consensus rather than
    // unverified self-reported capacity hints so a single spoofed number cannot top the list.
    peers.sort_by(|left, right| {
        (!accepts_anonymous_relay(left))
            .cmp(&(!accepts_anonymous_relay(right)))
            .then_with(|| Reverse(left.observed_by.len()).cmp(&Reverse(right.observed_by.len())))
            .then_with(|| left.relay.cmp(&right.relay))
            .then_with(|| left.node_key.cmp(&right.node_key))
    });
    tracing::debug!(
        event = "community_envelopes_verified",
        verifications = cache.verifications,
        cache_hits = cache.hits,
        peers = peers.len(),
        peers_with_version = peers
            .iter()
            .filter(|peer| peer.software_version.is_some())
            .count(),
    );
    (
        CommunitySnapshot {
            sampled_at: now,
            total_seed_count,
            seeds,
            peers,
        },
        cache.verifications,
        cache.hits,
    )
}

/// Verifies and merges bounded Gossip peer samples gathered from official seeds.
pub fn aggregate(samples: Vec<SeedSample>, total_seed_count: usize, now: u64) -> CommunitySnapshot {
    aggregate_with_stats(samples, total_seed_count, now).0
}

#[cfg(test)]
#[path = "community_tests.rs"]
mod tests;
