#[cfg(test)]
#[path = "configuration_tests.rs"]
mod tests;

use super::Settings;
use crate::{ConnectionLimits, Endpoint, OriginPolicy, SourcePolicy, storage, stun};
use anyhow::{Result, ensure};
use serde::Deserialize;
use std::{
    net::{IpAddr, SocketAddr},
    path::{Path, PathBuf},
};

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Configuration {
    pub listen: SocketAddr,
    pub database: PathBuf,
    pub identity_file: PathBuf,
    pub endpoint: Option<String>,
    #[serde(default)]
    origins: Origins,
    proxy: Option<Proxy>,
    #[serde(default)]
    pub connections: ConnectionLimits,
    #[serde(default)]
    pub stun: stun::Config,
    pub node: Settings,
}

#[derive(Default, Deserialize)]
#[serde(tag = "kind", rename_all = "snake_case", deny_unknown_fields)]
enum Origins {
    Public,
    #[default]
    Native,
    Allowlist {
        origins: Vec<String>,
        #[serde(default)]
        allow_localhost: bool,
    },
}
#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct Proxy {
    peers: Vec<IpAddr>,
    header: String,
}

// The strict Configuration decode validates all fields and rejects duplicate keys.
// This projection distinguishes omitted fields from explicit values equal to the
// base defaults without retaining a second copy of credentials or other settings.
#[derive(Deserialize)]
struct CapacityOverrides {
    #[serde(default)]
    connections: PoolOverrides,
    node: NodeOverrides,
}

#[derive(Default, Deserialize)]
struct PoolOverrides {
    senders: Option<usize>,
    receivers: Option<usize>,
    controls: Option<usize>,
}

#[derive(Deserialize)]
struct NodeOverrides {
    #[serde(default)]
    access: AccessOverrides,
}

#[derive(Default, Deserialize)]
struct AccessOverrides {
    max_resident_shares: Option<usize>,
}

impl Configuration {
    /// # Errors
    /// Rejects ambiguous endpoints, origins and authority configuration before binding.
    pub fn read(path: &Path) -> Result<Self> {
        Self::read_bytes(path, &std::fs::read(path)?)
    }

    /// # Errors
    /// Rejects an invalid public endpoint or a noncanonical listener address.
    pub fn public_endpoint(&self, address: SocketAddr) -> Result<Endpoint> {
        self.endpoint.as_deref().map_or_else(
            || Endpoint::parse(&format!("ws://{address}/v2/ws")),
            Endpoint::parse,
        )
    }

    /// # Errors
    /// Rejects an unreadable or incompatible relay ledger before a release switch.
    pub fn check_upgrade(&self) -> Result<()> {
        // The OS only chooses a dynamic port at bind time. Fresh storage needs
        // no previous identity, but a restart must prove an endpoint match.
        let relay = if self.endpoint.is_none() && self.listen.port() == 0 {
            None
        } else {
            Some(self.public_endpoint(self.listen)?.identity)
        };
        storage::check_upgrade(&self.database, relay)
    }

    pub(super) fn read_bytes(path: &Path, bytes: &[u8]) -> Result<Self> {
        Self::decode(path, bytes, super::CapacityDefaults::host)
    }

    fn decode(
        path: &Path,
        bytes: &[u8],
        defaults: impl FnOnce() -> super::CapacityDefaults,
    ) -> Result<Self> {
        let mut config: Self = serde_json::from_slice(bytes)?;
        if config.node.authority.is_none() {
            let overrides: CapacityOverrides = serde_json::from_slice(bytes)?;
            config.apply_defaults(defaults(), overrides);
        }
        let parent = path.parent().unwrap_or_else(|| Path::new("."));
        if config.database.is_relative() {
            config.database = parent.join(&config.database);
        }
        if config.identity_file.is_relative() {
            config.identity_file = parent.join(&config.identity_file);
        }
        config.node.validate()?;
        config.connections.validate()?;
        config.stun.validate()?;
        config.origin_policy()?;
        config.source_policy()?;
        ensure!(
            config.endpoint.is_some() || !config.listen.ip().is_unspecified(),
            "wildcard listen requires an explicit public endpoint"
        );
        if let Some(endpoint) = &config.endpoint {
            Endpoint::parse(endpoint)?;
        }
        Ok(config)
    }

    fn apply_defaults(&mut self, defaults: super::CapacityDefaults, overrides: CapacityOverrides) {
        let pools = defaults.pools();
        let explicit = overrides.connections;
        self.connections.senders = explicit.senders.unwrap_or(pools.senders);
        self.connections.receivers = explicit.receivers.unwrap_or(pools.receivers);
        self.connections.controls = explicit.controls.unwrap_or(pools.controls);
        if overrides.node.access.max_resident_shares.is_none() {
            self.node.access.max_resident_shares = self
                .node
                .access
                .max_resident_shares
                .max(defaults.resident_shares());
        }
        self.node.capacity_defaults = defaults;
    }

    /// # Errors
    /// Only exact HTTP(S) origins are accepted.
    pub fn origin_policy(&self) -> Result<OriginPolicy> {
        match &self.origins {
            Origins::Public => Ok(OriginPolicy::Public),
            Origins::Native => Ok(OriginPolicy::default()),
            Origins::Allowlist {
                origins,
                allow_localhost,
            } => OriginPolicy::new(origins.clone(), *allow_localhost),
        }
    }

    /// # Errors
    /// Proxy trust must name explicit peers and one source header.
    pub fn source_policy(&self) -> Result<SourcePolicy> {
        self.proxy.as_ref().map_or_else(
            || Ok(SourcePolicy::default()),
            |proxy| SourcePolicy::trusted_proxy(proxy.peers.clone(), &proxy.header),
        )
    }
}
