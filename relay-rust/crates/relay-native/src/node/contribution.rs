use super::{ContributionLimits, MonthlyBudget, Settings, settings::Ceiling};
use crate::Database;
use anyhow::{Result, ensure};
use serde::{Deserialize, Deserializer, Serialize};
use std::sync::{Arc, RwLock};

const DEFAULT_DAILY_BYTES: u64 = 20 * 1024 * 1024 * 1024;
// Reserve half of a node's average daily monthly allowance for its owner.
const MONTHLY_BUDGET_DAYS: u64 = 30;
const MONTHLY_PUBLIC_SHARE_DIVISOR: u64 = 2;
const MONTHLY_PUBLIC_DAILY_DIVISOR: u64 = MONTHLY_BUDGET_DAYS * MONTHLY_PUBLIC_SHARE_DIVISOR;
const DEFAULT_PUBLIC_CONNECTIONS: usize = 64;
// A public share requires at least one sender and one recipient connection.
pub const MIN_PUBLIC_CONNECTIONS: usize = 2;

const fn default_daily_bytes(relay_budget: Option<MonthlyBudget>) -> u64 {
    match relay_budget {
        Some(budget) => budget.bytes / MONTHLY_PUBLIC_DAILY_DIVISOR,
        None => DEFAULT_DAILY_BYTES,
    }
}

#[derive(Clone, Copy, Debug, Deserialize, Eq, PartialEq, Serialize)]
#[serde(deny_unknown_fields)]
pub struct Policy {
    pub enabled: bool,
    pub daily_bytes: Option<u64>,
    pub bytes_per_second: Option<u64>,
    pub connections: usize,
    pub host_uplink: Option<u64>,
}
impl Default for Policy {
    fn default() -> Self {
        Self {
            enabled: true,
            daily_bytes: None,
            bytes_per_second: None,
            connections: DEFAULT_PUBLIC_CONNECTIONS,
            host_uplink: None,
        }
    }
}
impl Policy {
    pub fn validate(&self) -> Result<()> {
        ensure!(
            self.daily_bytes.is_none_or(|n| i64::try_from(n).is_ok())
                && self.bytes_per_second != Some(0)
                && self.connections >= MIN_PUBLIC_CONNECTIONS
                && self.host_uplink != Some(0),
            "invalid contribution limits"
        );
        Ok(())
    }

    pub(super) fn apply_to(self, settings: &mut Settings) {
        let limit = settings.ceiling;
        settings.access.contributing = self.enabled;
        if self.enabled {
            let daily = self
                .daily_bytes
                .unwrap_or_else(|| default_daily_bytes(settings.relay_budget));
            let rate = match (self.bytes_per_second, limit.bytes_per_second) {
                (Some(a), Some(b)) => Some(a.min(b)),
                (a, b) => a.or(b),
            };
            settings.contribution = ContributionLimits {
                daily_bytes: Some(limit.daily_bytes.unwrap_or(u64::MAX).min(daily)),
                bytes_per_second: rate,
            };
            settings.host_uplink = self.host_uplink;
            settings.access.public_connections = limit
                .connections
                .unwrap_or(usize::MAX)
                .min(self.connections);
        } else {
            // Community caps stop applying once contribution is disabled so local
            // service keys follow only any explicit static ceiling in node.json.
            settings.contribution = ContributionLimits {
                daily_bytes: limit.daily_bytes,
                bytes_per_second: None,
            };
            settings.host_uplink = None;
            settings.access.public_connections = limit.connections.unwrap_or(usize::MAX);
        }
    }
}

#[derive(Clone, Copy, Debug, Default, Eq, PartialEq)]
pub enum LimitChange {
    #[default]
    Unchanged,
    Clear,
    Set(u64),
}

impl LimitChange {
    const fn from_option(value: Option<u64>) -> Self {
        match value {
            Some(limit) => Self::Set(limit),
            None => Self::Clear,
        }
    }

    const fn apply(self, current: Option<u64>) -> Option<u64> {
        match self {
            Self::Unchanged => current,
            Self::Clear => None,
            Self::Set(limit) => Some(limit),
        }
    }
}

impl<'de> Deserialize<'de> for LimitChange {
    fn deserialize<D: Deserializer<'de>>(deserializer: D) -> std::result::Result<Self, D::Error> {
        Option::<u64>::deserialize(deserializer).map(Self::from_option)
    }
}

#[derive(Clone, Copy, Debug, Default, Deserialize, Eq, PartialEq)]
#[serde(default, deny_unknown_fields)]
pub struct PolicyChanges {
    #[serde(deserialize_with = "specified")]
    pub enabled: Option<bool>,
    pub daily_bytes: LimitChange,
    pub bytes_per_second: LimitChange,
    #[serde(deserialize_with = "specified")]
    pub connections: Option<usize>,
    pub host_uplink: LimitChange,
}

// Required fields reject `null` rather than clearing to a default.
fn specified<'de, D: Deserializer<'de>, T: Deserialize<'de>>(
    deserializer: D,
) -> std::result::Result<Option<T>, D::Error> {
    T::deserialize(deserializer).map(Some)
}

impl From<Policy> for PolicyChanges {
    fn from(policy: Policy) -> Self {
        Self {
            enabled: Some(policy.enabled),
            daily_bytes: LimitChange::from_option(policy.daily_bytes),
            bytes_per_second: LimitChange::from_option(policy.bytes_per_second),
            connections: Some(policy.connections),
            host_uplink: LimitChange::from_option(policy.host_uplink),
        }
    }
}

impl PolicyChanges {
    pub const fn apply_to(self, current: Policy) -> Policy {
        Policy {
            enabled: match self.enabled {
                Some(enabled) => enabled,
                None => current.enabled,
            },
            daily_bytes: self.daily_bytes.apply(current.daily_bytes),
            bytes_per_second: self.bytes_per_second.apply(current.bytes_per_second),
            connections: match self.connections {
                Some(connections) => connections,
                None => current.connections,
            },
            host_uplink: self.host_uplink.apply(current.host_uplink),
        }
    }

    pub fn validate(&self) -> Result<()> {
        self.apply_to(Policy::default()).validate()
    }
}

#[derive(Clone, Copy, Debug)]
struct NodeBounds {
    ceiling: Ceiling,
    default_daily_bytes: u64,
}
impl Default for NodeBounds {
    fn default() -> Self {
        Self {
            ceiling: Ceiling::default(),
            default_daily_bytes: DEFAULT_DAILY_BYTES,
        }
    }
}

#[derive(Clone)]
pub struct Control {
    store: Database,
    bounds: Arc<RwLock<NodeBounds>>,
}
impl Control {
    pub fn new(store: Database) -> Self {
        Self {
            store,
            bounds: Arc::default(),
        }
    }
    pub(super) fn policy(&self) -> Result<Policy> {
        self.store.contribution_policy()
    }
    pub fn view(&self) -> Result<serde_json::Value> {
        let policy = self.store.contribution_policy()?;
        let bounds = *self.bounds.read().expect("contribution bounds");
        Ok(serde_json::json!({
            "policy": policy,
            "defaults": { "daily_bytes": bounds.default_daily_bytes },
            "ceiling": bounds.ceiling,
        }))
    }
    pub fn apply(&self, settings: &mut Settings) -> Result<()> {
        let policy = self.store.contribution_policy()?;
        policy.validate()?;
        policy.apply_to(settings);
        Ok(())
    }
    pub(super) fn record_node(&self, ceiling: Ceiling, relay_budget: Option<MonthlyBudget>) {
        *self.bounds.write().expect("contribution bounds") = NodeBounds {
            ceiling,
            default_daily_bytes: default_daily_bytes(relay_budget),
        };
    }
}

#[cfg(test)]
#[path = "contribution_tests.rs"]
mod tests;
