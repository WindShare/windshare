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
use windshare_relay_access::{
    build::NodeBuild,
    usage::{Admission, Load, NodePolicy, REPORT_INTERVAL_SECONDS},
};

const REPORT_STALE_SECONDS: u64 = 3 * REPORT_INTERVAL_SECONDS;
// Early retries are poor samples with second-resolution clocks.
const MIN_SAMPLE_SECONDS: u64 = REPORT_INTERVAL_SECONDS / 2;
// Allow one native report timeout (8 s) plus rounding of the two timestamps.
const MAX_SAMPLE_DRIFT_SECONDS: u64 = 10;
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
        })
    }

    pub const fn state(&self) -> NodeState {
        self.state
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

#[derive(Clone, Debug, PartialEq, Eq, Deserialize, Serialize)]
pub struct NodeLoadReport {
    pub created_at: u64,
    pub reported_at: u64,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub build: Option<NodeBuild>,
    pub load: Load,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub interval: Option<LoadInterval>,
}

// A missing interval means there is no trustworthy baseline for either metric.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Deserialize, Serialize)]
pub struct LoadInterval {
    pub seconds: u64,
    pub average_egress_bps: u64,
    pub admission_refusals: u64,
}

impl NodeDetails {
    fn new(node: Node, report: Option<NodeLoadReport>, now: u64) -> Self {
        let admission = node.admission();
        let cutoff_ready = admission != Admission::Accepting
            && report
                .as_ref()
                .is_some_and(|r| r.confirms(node.version, now) && r.load.resident_shares == 0);
        let report_stale = node.state != NodeState::Disabled
            && report
                .as_ref()
                .is_some_and(|r| now.saturating_sub(r.reported_at) > REPORT_STALE_SECONDS);
        Self {
            node,
            admission,
            report,
            cutoff_ready,
            report_stale,
        }
    }
}

impl NodeLoadReport {
    pub(crate) fn interval_until(
        &self,
        created_at: u64,
        received_at: u64,
        build: Option<&NodeBuild>,
        load: &Load,
    ) -> Option<LoadInterval> {
        // Counters are sampled on the node. Check elapsed time on both clocks
        // without requiring their absolute timestamps to agree.
        let elapsed = created_at.checked_sub(self.created_at)?;
        let receipts = received_at.checked_sub(self.reported_at)?;
        let window = MIN_SAMPLE_SECONDS..=REPORT_STALE_SECONDS;
        if !window.contains(&elapsed)
            || !window.contains(&receipts)
            || elapsed.abs_diff(receipts) > MAX_SAMPLE_DRIFT_SECONDS
        {
            return None;
        }

        // All three counters share the process lifetime. A reset in any of
        // them can reveal a restart even if wire traffic already caught up.
        if build != self.build.as_ref() || load.forwarded_bytes < self.load.forwarded_bytes {
            return None;
        }
        let bytes = load.wire_bytes.checked_sub(self.load.wire_bytes)?;
        // Keep zero exclusive to idle intervals, even below one bit per second.
        let bits = u128::from(bytes) * u128::from(u8::BITS);
        Some(LoadInterval {
            seconds: elapsed,
            average_egress_bps: u64::try_from(bits.div_ceil(u128::from(elapsed))).ok()?,
            admission_refusals: load
                .admission_refusals
                .checked_sub(self.load.admission_refusals)?,
        })
    }

    pub(crate) const fn confirms(&self, policy_version: u64, now: u64) -> bool {
        // Measure confirmation freshness on the authority receipt clock rather than
        // comparing the node's local wall clock against `now`.
        policy_version > 0
            && self.load.applied_policy_version == policy_version
            && now.saturating_sub(self.reported_at) <= 2 * REPORT_INTERVAL_SECONDS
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
        let entries = rows
            .into_iter()
            .map(|(_, value)| {
                let node: Node = serde_json::from_str(&value)?;
                let report = loads
                    .get(&key("node-load", &node.key))
                    .map(|value| serde_json::from_str::<NodeLoadReport>(value))
                    .transpose()?;
                Ok(NodeDetails::new(node, report, self.environment.now()))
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
        let report = load::<NodeLoadReport>(&self.store, &key("node-load", &node.key))?;
        Ok(NodeDetails::new(node, report, self.environment.now()))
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
