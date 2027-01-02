use super::{Identity, Runtime, Services, access::PublicAccess, usage::Reporter};
use anyhow::{Result, anyhow};
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use ed25519_dalek::SigningKey;
use hyper::body::Bytes;
use std::sync::atomic::Ordering;
use windshare_relay_access::{Credential, build::PublicVersion, trust};

use windshare_relay_access::descriptor::{
    DESCRIPTOR_VERSION, Envelope, MAX_PAYLOAD_BYTES, NODE_PLATFORM_NATIVE, PublicRelay, Purpose,
    offers_community_service,
};

// Re-sign self gossip envelopes at a cadence shorter than Discovery's 10m
// exchange period so healthy peers refresh monotonic issued_at timestamps while
// unauthenticated GET bursts avoid per-request signing and Runtime::state locks.
pub const GOSSIP_CACHE_TTL: u64 = 5 * 60;

#[derive(Clone)]
pub enum GossipDescriptor {
    /// Owner explicitly disabled community contribution on this self-hosted node.
    OptedOut,
    /// Node does not currently advertise a community relay or STUN service
    /// (for example an official seed or temporarily exhausted relay without STUN).
    ObserverOnly,
    /// Signed gossip descriptor for a contributing community node.
    Advertise(Envelope),
}

pub(super) struct CachedGossip {
    endpoint: String,
    revision: u64,
    valid_until: u64,
    descriptor: GossipDescriptor,
}

pub(super) struct CachedLive {
    endpoint: String,
    revision: u64,
    issued_at: u64,
    access: Option<PublicAccess>,
    body: Bytes,
}

/// Immutable node identity installed once at startup with pre-derived key material
/// so discovery and status checks never re-expand the seed or lock `Runtime::state`.
pub(super) struct InstalledIdentity {
    raw: Identity,
    signing_key: SigningKey,
    id: String,
    key_b64: String,
}

impl InstalledIdentity {
    fn new(raw: Identity) -> Self {
        let signing_key = raw.key();
        let verifying_key = signing_key.verifying_key().to_bytes();
        let id = super::identity::node_id(&verifying_key);
        let key_b64 = URL_SAFE_NO_PAD.encode(verifying_key);
        Self {
            raw,
            signing_key,
            id,
            key_b64,
        }
    }

    pub(super) const fn raw(&self) -> &Identity {
        &self.raw
    }

    pub(super) const fn signing_key(&self) -> &SigningKey {
        &self.signing_key
    }

    pub(super) fn id(&self) -> &str {
        &self.id
    }

    pub(super) fn key_b64(&self) -> &str {
        &self.key_b64
    }

    pub(super) fn owner(&self) -> Credential {
        self.raw.owner()
    }
}

struct DescriptorSnapshot {
    services: Services,
    access: Option<PublicAccess>,
    stun_urls: Vec<String>,
    zone: String,
    region: String,
    capacity_bytes_per_second: Option<u64>,
    authority: Option<super::usage::Authority>,
    public_relay: PublicRelay,
    operator: String,
    provider: String,
}

impl Runtime {
    /// # Errors
    /// The identity must be installed once before ingress starts.
    pub fn identify(&self, identity: Identity) -> Result<()> {
        self.identity
            .set(InstalledIdentity::new(identity))
            .map_err(|_| anyhow!("node identity already installed"))?;
        self.bump_descriptor_revision();
        Ok(())
    }

    /// Installs the binary identity for authority heartbeats and community Gossip.
    ///
    /// # Errors
    /// Rejects installing build identity more than once on the same runtime.
    pub fn set_build(&self, build: windshare_relay_access::build::NodeBuild) -> Result<()> {
        self.build
            .set(build)
            .map_err(|_| anyhow!("node build already installed"))?;
        self.bump_descriptor_revision();
        Ok(())
    }

    pub(crate) fn public_key_b64(&self) -> Option<&str> {
        self.identity.get().map(InstalledIdentity::key_b64)
    }

    pub(crate) fn open_console(
        &self,
        endpoint: &crate::Endpoint,
        store: &crate::Database,
    ) -> Result<()> {
        let Some(identity) = self.identity.get() else {
            return Ok(());
        };
        let authority = self
            .state
            .lock()
            .map_err(|_| anyhow!("node state"))?
            .settings
            .authority
            .clone();
        if let Some(console) = crate::console::Console::open(
            endpoint,
            store,
            self.access.clone(),
            identity.raw(),
            authority,
        )? {
            self.console
                .set(console)
                .map_err(|_| anyhow!("console already initialized"))?;
            self.bump_descriptor_revision();
        }
        Ok(())
    }

    pub(crate) fn reporter(&self) -> Result<Option<Reporter>> {
        let writer = self.lock_control()?;
        let state = self.state.lock().map_err(|_| anyhow!("node state"))?;
        self.reporting_authority
            .get_or_init(|| state.settings.authority.clone());
        let Some(authority) = state.settings.authority.clone() else {
            return Ok(None);
        };
        let store = state.control.clone();
        drop(state);
        let signing_key = self
            .identity
            .get()
            .ok_or_else(|| anyhow!("authority requires a node identity"))?
            .signing_key()
            .clone();
        let store = store.ok_or_else(|| anyhow!("authority requires persistent storage"))?;
        drop(writer);
        Reporter::new(
            self.clone(),
            store,
            signing_key,
            authority,
            self.build.get().cloned(),
        )
        .map(Some)
    }

    pub(crate) fn report_stun_ports(&self, ports: impl Iterator<Item = u16>) -> Result<()> {
        let mut ports: Vec<_> = ports.collect();
        ports.sort_unstable();
        ports.dedup();
        let mut state = self.state.lock().map_err(|_| anyhow!("node state"))?;
        state.bound_stun_ports = Some(ports);
        self.bump_descriptor_revision();
        drop(state);
        Ok(())
    }

    fn descriptor_snapshot(
        &self,
        timestamp: i64,
        endpoint: &crate::Endpoint,
    ) -> Result<DescriptorSnapshot> {
        let state = self.state.lock().map_err(|_| anyhow!("node state"))?;
        let mut services = state.settings.services;
        // The kernel may select an ephemeral port or refuse one address family.
        // Only advertise STUN after a listener exists, honoring explicit NAT port mappings.
        let stun_urls =
            if !services.stun || state.bound_stun_ports.as_ref().is_some_and(Vec::is_empty) {
                Vec::new()
            } else if !state.settings.stun_urls.is_empty() {
                state.settings.stun_urls.clone()
            } else {
                let url = url::Url::parse(endpoint.as_str())?;
                let host = url.host_str().ok_or_else(|| anyhow!("missing STUN host"))?;
                state
                    .bound_stun_ports
                    .iter()
                    .flatten()
                    .take(windshare_relay_access::descriptor::MAX_STUN_URLS)
                    .map(|port| format!("stun:{host}:{port}"))
                    .collect()
            };
        services.stun = !stun_urls.is_empty();
        let access = self.access.public_access(timestamp.unsigned_abs());
        let public_relay = match access {
            _ if !state.settings.access.contributing => PublicRelay::Disabled,
            None => PublicRelay::Unavailable,
            _ if state.storage_failed || !services.relay => PublicRelay::Unavailable,
            _ if state.budgets.public_exhausted(&state.settings, timestamp)
                || state.budgets.node_remaining(&state.settings) == 0 =>
            {
                PublicRelay::BudgetExhausted
            }
            _ if state.unavailable => PublicRelay::Unavailable,
            Some(access) => PublicRelay::Enabled {
                anonymous: access.anonymous,
            },
        };
        Ok(DescriptorSnapshot {
            services,
            access,
            stun_urls,
            zone: state.settings.zone.clone(),
            region: state.settings.region.clone(),
            capacity_bytes_per_second: state
                .settings
                .contribution
                .bytes_per_second
                .or(state.settings.ceiling.bytes_per_second),
            operator: state.settings.operator.clone(),
            provider: state.settings.provider.clone(),
            authority: state.settings.authority.clone(),
            public_relay,
        })
    }

    pub(crate) fn descriptor(&self, endpoint: &crate::Endpoint) -> Result<Bytes> {
        self.live_descriptor(endpoint, super::now)
    }

    fn live_descriptor(
        &self,
        endpoint: &crate::Endpoint,
        clock: impl FnOnce() -> i64,
    ) -> Result<Bytes> {
        // Only Live readers share this lock. A burst at a second boundary should
        // perform one signature without keeping the egress ledger locked.
        let mut cache = self
            .live_cache
            .lock()
            .map_err(|_| anyhow!("live descriptor cache"))?;
        let timestamp = clock();
        let now = timestamp.unsigned_abs();
        let revision = self.descriptor_revision.load(Ordering::Acquire);
        if let Some(cached) = cache.as_ref()
            && cached.issued_at == now
            && cached.revision == revision
            && cached.endpoint == endpoint.as_str()
            && cached.access == self.access.public_access(now)
        {
            return Ok(cached.body.clone());
        }
        let snapshot = self.descriptor_snapshot(timestamp, endpoint)?;
        let envelope = self.sign_envelope(endpoint, Purpose::Live, now, &snapshot)?;
        // The frontend owns this routing hint. It is neither a signed relay
        // permission nor part of the node's gossip record.
        let frontend = match endpoint.mount() {
            "" => "/",
            mount => mount,
        };
        let body = Bytes::from(serde_json::to_vec(&serde_json::json!({
            "version": envelope.version,
            "relay_url": endpoint.relay_url(),
            "pairing": { (frontend): endpoint.pairing_path() },
            "descriptor": envelope.descriptor,
            "signature": envelope.signature,
        }))?);
        if self.descriptor_revision.load(Ordering::Acquire) == revision {
            *cache = Some(CachedLive {
                endpoint: endpoint.as_str().to_owned(),
                revision,
                issued_at: now,
                access: snapshot.access,
                body: body.clone(),
            });
            drop(cache);
            tracing::trace!(
                event = "discovery_live_descriptor_cached",
                revision,
                issued_at = now
            );
        }
        Ok(body)
    }

    pub(crate) fn gossip_descriptor(&self, endpoint: &crate::Endpoint) -> Result<GossipDescriptor> {
        self.gossip_descriptor_at(endpoint, super::now())
    }

    pub(crate) fn gossip_descriptor_at(
        &self,
        endpoint: &crate::Endpoint,
        timestamp: i64,
    ) -> Result<GossipDescriptor> {
        // Only Gossip readers share this lock, coalescing refreshes without
        // holding the egress ledger across signing.
        let mut cache = self
            .gossip_cache
            .lock()
            .map_err(|_| anyhow!("gossip descriptor cache"))?;
        let now = timestamp.unsigned_abs();
        let revision = self.descriptor_revision.load(Ordering::Acquire);
        if let Some(cached) = cache.as_ref()
            && cached.revision == revision
            && cached.endpoint == endpoint.as_str()
            && now < cached.valid_until
        {
            return Ok(cached.descriptor.clone());
        }
        let snapshot = self.descriptor_snapshot(timestamp, endpoint)?;
        let descriptor = if snapshot.public_relay == PublicRelay::Disabled {
            GossipDescriptor::OptedOut
        } else if !offers_community_service(
            snapshot.authority.is_some(),
            snapshot.services.relay,
            snapshot.services.stun,
            snapshot.public_relay,
        ) {
            GossipDescriptor::ObserverOnly
        } else {
            GossipDescriptor::Advertise(self.sign_envelope(
                endpoint,
                Purpose::Gossip,
                now,
                &snapshot,
            )?)
        };
        let rollover = u64::try_from(self.next_rollover.load(Ordering::Acquire)).unwrap_or(0);
        let valid_until = now.saturating_add(GOSSIP_CACHE_TTL).min(rollover);
        if self.descriptor_revision.load(Ordering::Acquire) == revision && now < valid_until {
            *cache = Some(CachedGossip {
                endpoint: endpoint.as_str().to_owned(),
                revision,
                valid_until,
                descriptor: descriptor.clone(),
            });
            drop(cache);
            tracing::debug!(
                event = "discovery_gossip_descriptor_cached",
                revision,
                valid_until,
                advertised = matches!(descriptor, GossipDescriptor::Advertise(_)),
            );
        }
        Ok(descriptor)
    }

    #[cfg(test)]
    pub(crate) fn sign_descriptor(
        &self,
        endpoint: &crate::Endpoint,
        purpose: Purpose,
    ) -> Result<Envelope> {
        let timestamp = super::now();
        let snapshot = self.descriptor_snapshot(timestamp, endpoint)?;
        self.sign_envelope(endpoint, purpose, timestamp.unsigned_abs(), &snapshot)
    }

    fn sign_envelope(
        &self,
        endpoint: &crate::Endpoint,
        purpose: Purpose,
        now: u64,
        snapshot: &DescriptorSnapshot,
    ) -> Result<Envelope> {
        let identity = self
            .identity
            .get()
            .ok_or_else(|| anyhow!("missing node identity"))?;
        let login_page = snapshot
            .access
            .as_ref()
            .filter(|_| snapshot.services.relay)
            .and_then(|access| self.console.get()?.login_page(access));
        let mut descriptor = serde_json::json!({
            "version": DESCRIPTOR_VERSION,
            "node_id": identity.id(),
            "node_key": identity.key_b64(),
            "relay_endpoint": endpoint.as_str(),
            "services": snapshot.services,
            "stun": snapshot.stun_urls,
            "zone": snapshot.zone,
            "region": snapshot.region,
            "public_capacity_bytes_per_second": snapshot.capacity_bytes_per_second,
            "operator": snapshot.operator,
            "provider": snapshot.provider,
            "platform": NODE_PLATFORM_NATIVE,
            "classes": ["owner", "priority", "standard", "lowest"],
            "issued_at": now,
            "expires_at": now + purpose.lifetime(),
            "public_relay": snapshot.public_relay,
            "account_login_page": login_page,
            "console_url": self.console.get().map(crate::console::Console::origin),
            "authority": snapshot.authority,
        });
        if purpose == Purpose::Gossip
            && let Some(build) = self.build.get()
        {
            descriptor["software_version"] = serde_json::to_value(PublicVersion::from(build))?;
        }
        let mut payload = serde_json::to_vec(&descriptor)?;
        if payload.len() > MAX_PAYLOAD_BYTES
            && let Some(fields) = descriptor.as_object_mut()
            && fields.remove("software_version").is_some()
        {
            tracing::debug!(
                event = "discovery_version_omitted",
                node_id = identity.id(),
                reason = "descriptor_size",
                payload_bytes = payload.len(),
            );
            payload = serde_json::to_vec(&descriptor)?;
        }
        let signed = trust::sign(purpose.domain(), &payload, identity.signing_key());
        Ok(Envelope {
            version: DESCRIPTOR_VERSION,
            descriptor: URL_SAFE_NO_PAD.encode(&payload),
            signature: URL_SAFE_NO_PAD.encode(&signed[payload.len()..]),
        })
    }
}

#[cfg(test)]
#[path = "descriptor_tests.rs"]
mod tests;
