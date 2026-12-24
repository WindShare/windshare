use super::{ContributionLimits, MonthlyBudget, Settings};
use crate::{ConnectionLimits, connection::CapacityTier};
use anyhow::{Result, ensure};
use serde::{Deserialize, Deserializer, Serialize};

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
    pub connections: Option<usize>,
    pub host_uplink: Option<u64>,
}
impl Default for Policy {
    fn default() -> Self {
        Self {
            enabled: true,
            daily_bytes: None,
            bytes_per_second: None,
            connections: None,
            host_uplink: None,
        }
    }
}
impl Policy {
    pub fn validate(&self) -> Result<()> {
        ensure!(
            self.daily_bytes.is_none_or(|n| i64::try_from(n).is_ok())
                && self.bytes_per_second != Some(0)
                && self.connections.is_none_or(|n| n >= MIN_PUBLIC_CONNECTIONS)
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
            settings.access.public_connections = self
                .connections
                .unwrap_or(DEFAULT_PUBLIC_CONNECTIONS)
                .min(limit.connections.unwrap_or(usize::MAX));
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
pub enum LimitChange<T> {
    #[default]
    Unchanged,
    Clear,
    Set(T),
}

impl<T: Copy> LimitChange<T> {
    const fn from_option(value: Option<T>) -> Self {
        match value {
            Some(limit) => Self::Set(limit),
            None => Self::Clear,
        }
    }

    const fn apply(self, current: Option<T>) -> Option<T> {
        match self {
            Self::Unchanged => current,
            Self::Clear => None,
            Self::Set(limit) => Some(limit),
        }
    }
}

impl<'de, T: Deserialize<'de> + Copy> Deserialize<'de> for LimitChange<T> {
    fn deserialize<D: Deserializer<'de>>(deserializer: D) -> std::result::Result<Self, D::Error> {
        Option::<T>::deserialize(deserializer).map(Self::from_option)
    }
}

#[derive(Clone, Copy, Debug, Default, Deserialize, Eq, PartialEq)]
#[serde(default, deny_unknown_fields)]
pub struct PolicyChanges {
    #[serde(deserialize_with = "specified")]
    pub enabled: Option<bool>,
    pub daily_bytes: LimitChange<u64>,
    pub bytes_per_second: LimitChange<u64>,
    pub connections: LimitChange<usize>,
    pub host_uplink: LimitChange<u64>,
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
            connections: LimitChange::from_option(policy.connections),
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
            connections: self.connections.apply(current.connections),
            host_uplink: self.host_uplink.apply(current.host_uplink),
        }
    }

    pub fn validate(&self) -> Result<()> {
        self.apply_to(Policy::default()).validate()
    }
}

impl Policy {
    pub(super) fn view(self, settings: &Settings, limits: ConnectionLimits) -> serde_json::Value {
        // Public traffic can fill the standard tier, but never the owner's reserve.
        // Report aggregate limits, independent of current usage and per-source admission.
        let tier = CapacityTier::Standard;
        serde_json::json!({
            "policy": self,
            "defaults": {
                "daily_bytes": default_daily_bytes(settings.relay_budget),
                "connections": DEFAULT_PUBLIC_CONNECTIONS,
            },
            "ceiling": settings.ceiling,
            "capacity": {
                "senders": limits.sender_limit(tier).min(settings.access.share_limit(tier)),
                "receivers": limits.receiver_limit(tier),
                "receiver_reserve_divisor": crate::connection::RECEIVER_RESERVE_DIVISOR,
            },
        })
    }
}

#[cfg(test)]
#[path = "contribution_tests.rs"]
mod tests;
