mod heartbeat;
mod sampling;

pub use heartbeat::REPORT_STALE_SECONDS;
pub use heartbeat::{NodeHeartbeat, NodeLoadReport};
pub use sampling::{ConnectionRefusals, IntervalReport, LoadInterval, RelayReceipt, RelaySample};

use crate::{
    Authority, Environment, Fault, Store,
    fleet::{
        NodeState,
        topology::{Role, Spec, Status, public_key},
    },
    store::{key, load, save},
};
use anyhow::Result;
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use serde::{Deserialize, Serialize};
use std::collections::BTreeMap;
use windshare_relay_access::usage::{Admission, NodePolicy};

const NODE_PAGE_SIZE: usize = 1000;

#[derive(Clone, Copy, Debug, Deserialize, Serialize, PartialEq, Eq)]
#[serde(rename_all = "lowercase")]
pub enum Zone {
    Global,
    Cn,
}

impl Zone {
    pub fn parse(raw: &str) -> Option<Self> {
        match raw {
            "global" => Some(Self::Global),
            "cn" => Some(Self::Cn),
            _ => None,
        }
    }
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum SeedHeartbeat {
    Fresh,
    Unreported,
    Stale,
}

impl SeedHeartbeat {
    pub const fn from_report(has_report: bool, stale: bool) -> Self {
        if !has_report {
            Self::Unreported
        } else if stale {
            Self::Stale
        } else {
            Self::Fresh
        }
    }
}

#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
pub struct SeedCandidate {
    pub alias: String,
    pub relay: String,
    pub state: NodeState,
    pub heartbeat: SeedHeartbeat,
}

#[derive(Clone, Debug, Deserialize, Serialize)]
pub struct Node {
    pub key: [u8; 32],
    pub spec: Spec,
    state: NodeState,
    pub anonymous: bool,
    pub version: u64,
    // The policy revision at enrollment or reactivation identifies one
    // uninterrupted lifetime, even across removal and reuse of a node key.
    #[serde(default)]
    pub(crate) enabled_version: u64,
}

impl Node {
    pub(crate) fn new(spec: Spec, state: NodeState, version: u64) -> Result<Self> {
        let key = public_key(&spec.node_key)?;
        let anonymous = spec.zone == Zone::Global;
        Ok(Self {
            key,
            spec,
            state,
            anonymous,
            version,
            enabled_version: version,
        })
    }

    pub const fn state(&self) -> NodeState {
        self.state
    }

    pub(crate) fn reporting_capacity(&self) -> Option<u32> {
        // Draining relays can still carry existing sessions.
        (self.state != NodeState::Disabled && self.spec.roles.contains(&Role::Relay))
            .then_some(self.spec.capacity_mbps)
    }

    pub const fn status(&self) -> Option<Status> {
        match self.state {
            NodeState::Canary => Some(Status::Canary),
            NodeState::Active => Some(Status::Active),
            NodeState::Draining => Some(Status::Draining),
            NodeState::Disabled => None,
        }
    }

    pub fn admission(&self) -> Admission {
        match self.state {
            NodeState::Disabled => Admission::Disabled,
            NodeState::Canary | NodeState::Active if self.spec.roles.contains(&Role::Relay) => {
                Admission::Accepting
            }
            NodeState::Canary | NodeState::Active | NodeState::Draining => Admission::Draining,
        }
    }

    pub(crate) fn policy(&self) -> NodePolicy {
        NodePolicy {
            version: self.version,
            admission: self.admission(),
            anonymous: self.anonymous,
        }
    }

    pub(crate) fn set_state(&mut self, state: NodeState) -> Result<()> {
        let before = self.admission();
        self.state = state;
        if self.admission() != before {
            self.bump_version()?;
        }
        if before == Admission::Disabled && state != NodeState::Disabled {
            self.enabled_version = self.version;
        }
        Ok(())
    }

    pub(crate) fn set_anonymous(&mut self, value: bool) -> Result<bool> {
        if self.anonymous == value {
            return Ok(false);
        }
        self.anonymous = value;
        self.bump_version()?;
        Ok(true)
    }

    fn bump_version(&mut self) -> Result<()> {
        self.version = self.version.checked_add(1).ok_or(Fault::Invalid)?;
        Ok(())
    }
}

// Preserve the stored record while making the scope of the counter explicit
// to administrators. Heartbeats and directory revisions advance independently.
#[derive(Serialize)]
#[serde(remote = "Node")]
struct ConsoleNode {
    key: [u8; 32],
    spec: Spec,
    state: NodeState,
    anonymous: bool,
    #[serde(rename = "policy_version")]
    version: u64,
}

#[derive(Serialize)]
pub struct NodeDetails {
    #[serde(flatten, with = "ConsoleNode")]
    pub node: Node,
    pub admission: Admission,
    pub report: Option<NodeLoadReport>,
    pub cutoff_ready: bool,
    pub report_stale: bool,
}

#[derive(Deserialize)]
struct LoadReceipt {
    reported_at: u64,
}

#[cfg(any(test, target_arch = "wasm32"))]
pub fn last_reported_at(store: &impl Store, node: &[u8; 32]) -> Result<Option<u64>> {
    Ok(load::<LoadReceipt>(store, &key("node-load", node))?.map(|row| row.reported_at))
}

impl NodeDetails {
    fn from_stored(node: Node, raw: Option<&str>, now: u64) -> Result<Self> {
        let report = raw
            .map(|value| NodeLoadReport::decode(&node, value))
            .transpose()?;
        let admission = node.admission();
        let cutoff_ready = report
            .as_ref()
            .is_some_and(|r| r.heartbeat.permits_cutoff(&node, now));
        let report_stale = node.state != NodeState::Disabled
            && report.as_ref().is_some_and(|r| {
                now.saturating_sub(r.heartbeat.reported_at) > REPORT_STALE_SECONDS
            });
        Ok(Self {
            node,
            admission,
            report,
            cutoff_ready,
            report_stale,
        })
    }
}

#[derive(Serialize)]
pub struct NodePage {
    pub entries: Vec<NodeDetails>,
    pub next_cursor: Option<String>,
}

#[derive(Clone, Copy, Debug, Deserialize)]
#[serde(
    tag = "field",
    content = "value",
    rename_all = "snake_case",
    deny_unknown_fields
)]
pub enum NodePolicyChange {
    AnonymousSharing(bool),
}

impl<R: Store, E: Environment> Authority<R, E> {
    /// Lists non-disabled enrolled nodes with lightweight heartbeat status for
    /// stateless community Gossip sampling, without serializing full load bodies.
    ///
    /// # Errors
    /// Requires a live administrator session and readable node records.
    pub fn community_seeds(&self, session: &str) -> Result<Vec<SeedCandidate>> {
        self.require_admin(session)?;
        let now = self.environment.now();
        let mut nodes = Vec::new();
        for (_, value) in self.store.scan("node/", None)? {
            let node: Node = serde_json::from_str(&value)?;
            if node.state != NodeState::Disabled {
                nodes.push(node);
            }
        }
        if nodes.is_empty() {
            return Ok(Vec::new());
        }
        let loads: BTreeMap<_, _> = self.store.scan("node-load/", None)?.into_iter().collect();
        let mut seeds = Vec::with_capacity(nodes.len());
        for node in nodes {
            let reported_at = loads
                .get(&key("node-load", &node.key))
                .map(|raw| serde_json::from_str::<LoadReceipt>(raw).map(|r| r.reported_at))
                .transpose()?;
            let stale = reported_at
                .is_some_and(|reported| now.saturating_sub(reported) > REPORT_STALE_SECONDS);
            seeds.push(SeedCandidate {
                alias: node.spec.alias,
                relay: node.spec.relay,
                state: node.state,
                heartbeat: SeedHeartbeat::from_report(reported_at.is_some(), stale),
            });
        }
        tracing::debug!(
            event = "authority_community_seeds_listed",
            count = seeds.len()
        );
        Ok(seeds)
    }

    /// # Errors
    /// Requires a live administrator session and readable node records.
    pub fn nodes(&self, session: &str, after: Option<[u8; 32]>) -> Result<NodePage> {
        self.require_admin(session)?;
        self.node_page(after)
    }

    pub(crate) fn node_page(&self, after: Option<[u8; 32]>) -> Result<NodePage> {
        let after_node = after.map(|id| key("node", &id));
        let mut rows =
            self.store
                .scan_after("node/", after_node.as_deref(), Some(NODE_PAGE_SIZE + 1))?;
        let has_more = rows.len() > NODE_PAGE_SIZE;
        rows.truncate(NODE_PAGE_SIZE);

        // Every load belongs to an enrolled node. The shared key order and cursor
        // keep the selected nodes' load records in one bounded scan.
        let after_load = after.map(|id| key("node-load", &id));
        let loads: BTreeMap<_, _> = self
            .store
            .scan_after("node-load/", after_load.as_deref(), Some(rows.len()))?
            .into_iter()
            .collect();
        let now = self.environment.now();
        let entries = rows
            .into_iter()
            .map(|(_, value)| {
                let node: Node = serde_json::from_str(&value)?;
                let raw = loads.get(&key("node-load", &node.key));
                NodeDetails::from_stored(node, raw.map(String::as_str), now)
            })
            .collect::<Result<Vec<_>>>()?;
        let next_cursor = entries
            .last()
            .filter(|_| has_more)
            .map(|entry| URL_SAFE_NO_PAD.encode(entry.node.key));
        tracing::debug!(
            event = "authority_nodes_listed",
            continued = after.is_some(),
            count = entries.len(),
            has_more
        );
        Ok(NodePage {
            entries,
            next_cursor,
        })
    }

    /// # Errors
    /// Requires a live administrator session and an existing node.
    pub fn node_by_key(&self, session: &str, id: &[u8; 32]) -> Result<NodeDetails> {
        self.require_admin(session)?;
        let record = key("node", id);
        let node = load(&self.store, &record)?;
        tracing::debug!(event = "authority_node_read", node_key = %record, found = node.is_some());
        self.node_details(node.ok_or(Fault::NodeNotFound)?)
    }

    pub(crate) fn node_details(&self, node: Node) -> Result<NodeDetails> {
        let raw = self.store.get(&key("node-load", &node.key))?;
        NodeDetails::from_stored(node, raw.as_deref(), self.environment.now())
    }

    /// # Errors
    /// Requires a live administrator session and an enrolled node with a writable revision.
    pub fn set_node_policy(
        &mut self,
        session: &str,
        public_key: &[u8; 32],
        change: NodePolicyChange,
    ) -> Result<Node> {
        self.require_admin(session)?;
        let record = key("node", public_key);
        let mut node: Node = load(&self.store, &record)?.ok_or(Fault::Invalid)?;
        match change {
            NodePolicyChange::AnonymousSharing(value) => {
                if !node.set_anonymous(value)? {
                    return Ok(node);
                }
            }
        }
        save(&mut self.store, &record, &node)?;
        tracing::info!(
            event = "node_policy_saved",
            node = record,
            ?change,
            version = node.version
        );
        Ok(node)
    }
}
