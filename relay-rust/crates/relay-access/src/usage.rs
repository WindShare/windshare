//! Authority traffic records are transport-neutral and never contain content metadata.
mod intervals;
use crate::{AccountId, Issuer, build::NodeBuild, entitlement::Entitlement};
use alloc::{boxed::Box, string::String, vec::Vec};
use core::num::NonZeroU64;
pub use intervals::{
    DAY_MILLIS, DayIntervalMs, MAX_RECORD_INTERVALS, MILLIS_PER_SECOND, canonicalize, union,
};
use serde::{Deserialize, Serialize};

pub const REPORT_INTERVAL_SECONDS: u64 = 60;
// Accept previously queued batches while keeping new batches within the wire limit
// even when all IDs, days and byte counts use their longest JSON representation.
pub const MAX_REPORT_RECORDS: usize = 4096;
pub const USAGE_BATCH_ENTRIES: usize = 2048;
pub const STATUS_BATCH_ENTRIES: usize = 1024;
pub const MAX_REPORT_BYTES: usize = 512 * 1024;
// Matches the signed 64-bit SQLite integer range used by relay node outboxes.
pub const MAX_USAGE_SEQ: u64 = i64::MAX.cast_unsigned();
pub const USAGE_DOMAIN: &[u8] = b"windshare/node-usage/v2\0";
pub const RESPONSE_DOMAIN: &[u8] = b"windshare/authority-response/v4\0";

#[derive(Clone, Debug, Eq, PartialEq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct UsageRecord {
    pub account: AccountId,
    pub day: u64,
    pub bytes: u64,
    #[serde(
        rename = "priority_intervals_ms",
        default,
        skip_serializing_if = "Vec::is_empty"
    )]
    pub priority_intervals: Vec<DayIntervalMs>,
}

impl UsageRecord {
    pub fn valid(&self, created_at: u64) -> bool {
        self.account != [0; 16]
            && (self.bytes > 0 || !self.priority_intervals.is_empty())
            && intervals::valid(&self.priority_intervals, self.day, created_at)
            && self.day <= created_at / crate::entitlement::DAY_SECONDS
    }
}

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum BudgetError {
    ResetDayOutOfRange,
    BytesOutOfRange,
}

impl core::fmt::Display for BudgetError {
    fn fmt(&self, f: &mut core::fmt::Formatter<'_>) -> core::fmt::Result {
        match self {
            Self::ResetDayOutOfRange => f.write_str("billing reset day must be 1..28 UTC"),
            Self::BytesOutOfRange => f.write_str("relay budget exceeds storage range"),
        }
    }
}

impl core::error::Error for BudgetError {}

#[derive(Clone, Copy, Debug, Deserialize, Eq, PartialEq, Serialize)]
#[serde(deny_unknown_fields)]
pub struct MonthlyBudget {
    pub bytes: u64,
    pub reset_day_utc: u8,
}

impl MonthlyBudget {
    pub const MIN_RESET_DAY_UTC: u8 = 1;
    pub const MAX_RESET_DAY_UTC: u8 = 28;
    // Matches the signed 64-bit SQLite ledger range on relay nodes.
    pub const MAX_BYTES: u64 = i64::MAX.cast_unsigned();

    /// # Errors
    /// Rejects reset days outside `1..=28` UTC and budgets above the signed 64-bit storage range.
    pub const fn validate(self) -> Result<(), BudgetError> {
        if self.reset_day_utc < Self::MIN_RESET_DAY_UTC
            || self.reset_day_utc > Self::MAX_RESET_DAY_UTC
        {
            return Err(BudgetError::ResetDayOutOfRange);
        }
        if self.bytes > Self::MAX_BYTES {
            return Err(BudgetError::BytesOutOfRange);
        }
        Ok(())
    }

    pub const fn valid(self) -> bool {
        self.validate().is_ok()
    }
}

#[derive(Clone, Copy, Debug, Eq, PartialEq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct PoolLoad {
    pub in_use: u64,
    pub limit: u64,
    pub authenticated_limit: u64,
    pub anonymous_limit: u64,
    pub refusals: u64,
}

#[derive(Clone, Copy, Debug, Eq, PartialEq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct PublicConnectionLoad {
    pub senders: u64,
    pub receivers: u64,
    pub limit: u64,
    pub sender_limit: u64,
    pub refusals: u64,
}

#[derive(Clone, Copy, Debug, Eq, PartialEq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct ConnectionLoad {
    pub senders: PoolLoad,
    pub receivers: PoolLoad,
    pub controls: PoolLoad,
    #[serde(default)]
    pub attempt_rate_refusals: u64,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub public: Option<PublicConnectionLoad>,
}

/// Lightweight node-health counters piggybacked on authority usage reports.
///
/// Detailed node-local forwarding timing and throughput buckets remain in
/// per-node logs (`node_load_summary`) instead of expanding this signed wire
/// contract and single-row authority state.
#[derive(Clone, Debug, Eq, PartialEq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Load {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub relay_budget: Option<MonthlyBudget>,
    // Drain requires explicit evidence. An omitted resident count cannot
    // acknowledge that all shares have left the node.
    pub applied_policy_version: u64,
    pub resident_shares: u64,
    pub active_sessions: u64,
    pub wire_bytes: u64,
    pub forwarded_bytes: u64,
    pub admission_refusals: u64,
    // The first status can precede listener startup. An absent observation
    // must not look like a live node with three empty pools.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub connections: Option<Box<ConnectionLoad>>,
}

#[derive(Clone, Debug, Eq, PartialEq, Serialize, Deserialize)]
#[serde(tag = "kind", rename_all = "snake_case", deny_unknown_fields)]
pub enum ReportBody {
    Usage {
        seq: NonZeroU64,
        records: Vec<UsageRecord>,
    },
    EntitlementLookup {
        accounts: Vec<AccountId>,
    },
    Status {
        resident_accounts: Vec<AccountId>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        build: Option<NodeBuild>,
        load: Load,
    },
}

#[derive(Clone, Debug, Eq, PartialEq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Batch {
    pub id: [u8; 16],
    pub node: [u8; 32],
    pub issuer: Issuer,
    pub created_at: u64,
    pub body: ReportBody,
}

impl Batch {
    pub fn valid(&self) -> bool {
        if self.id == [0; 16] || self.node == [0; 32] || self.issuer == [0; 32] {
            return false;
        }
        match &self.body {
            ReportBody::Usage { seq, records } => {
                seq.get() <= MAX_USAGE_SEQ
                    && !records.is_empty()
                    && records.len() <= MAX_REPORT_RECORDS
                    && records.iter().all(|record| record.valid(self.created_at))
            }
            ReportBody::EntitlementLookup { accounts } => {
                !accounts.is_empty()
                    && accounts.len() <= STATUS_BATCH_ENTRIES
                    && accounts[0] != [0; 16]
                    && accounts.windows(2).all(|p| p[0] < p[1])
            }
            ReportBody::Status {
                resident_accounts,
                load,
                ..
            } => {
                resident_accounts.len() <= STATUS_BATCH_ENTRIES
                    && resident_accounts.iter().all(|account| *account != [0; 16])
                    && load.relay_budget.is_none_or(MonthlyBudget::valid)
            }
        }
    }
}

#[derive(Clone, Copy, Debug, Eq, PartialEq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct AccountEntitlement {
    pub account: AccountId,
    pub entitlement: Entitlement,
}

/// Balances follow sorted, distinct current-day priority accounts in the request.
///
/// Omitting repeated account IDs and day bounds keeps a full reply within budget.
#[derive(Clone, Copy, Debug, Eq, PartialEq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct SettlementBalance {
    pub version: u64,
    #[serde(rename = "bytes")]
    pub remaining_bytes: u64,
    #[serde(rename = "seconds")]
    pub remaining_priority_seconds: u64,
}

impl From<Entitlement> for SettlementBalance {
    fn from(snapshot: Entitlement) -> Self {
        Self {
            version: snapshot.version,
            remaining_bytes: snapshot.remaining_bytes,
            remaining_priority_seconds: snapshot.remaining_priority_seconds,
        }
    }
}

impl SettlementBalance {
    pub const fn entitlement(self, issued_at: u64) -> Entitlement {
        Entitlement {
            day: issued_at / crate::entitlement::DAY_SECONDS,
            version: self.version,
            valid_until: crate::entitlement::expires_at(issued_at),
            remaining_bytes: self.remaining_bytes,
            remaining_priority_seconds: self.remaining_priority_seconds,
        }
    }
}

pub fn priority_accounts(
    records: &[UsageRecord],
    issued_at: u64,
) -> alloc::collections::BTreeSet<AccountId> {
    let day = issued_at / crate::entitlement::DAY_SECONDS;
    records
        .iter()
        .filter(|r| r.day == day && !r.priority_intervals.is_empty())
        .map(|r| r.account)
        .collect()
}

#[derive(Clone, Copy, Debug, Eq, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum Admission {
    Accepting,
    Draining,
    Disabled,
}

/// Versioned independently of response time, including several changes in one second.
#[derive(Clone, Copy, Debug, Eq, PartialEq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct NodePolicy {
    pub version: u64,
    pub admission: Admission,
    pub anonymous: bool,
}

#[derive(Clone, Copy, Debug, Eq, PartialEq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct SyncWatermarks {
    pub block_version: u64,
    pub revocation_seq: u64,
}

#[derive(Clone, Debug, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Reply<T> {
    pub request: [u8; 16],
    pub node: [u8; 32],
    pub issuer: Issuer,
    pub generation: u64,
    pub issued_at: u64,
    pub result: T,
}

#[derive(Clone, Debug, Eq, PartialEq, Serialize, Deserialize)]
#[serde(tag = "kind", rename_all = "snake_case", deny_unknown_fields)]
pub enum ReportResult {
    Entitlements {
        entitlements: Vec<AccountEntitlement>,
    },
    UsageReceived {
        acknowledged_seq: u64,
    },
    UsageSettled {
        acknowledged_seq: u64,
        balances: Vec<SettlementBalance>,
    },
    UsageConflict {
        acknowledged_seq: u64,
    },
    Status {
        entitlements: Vec<AccountEntitlement>,
        sync: Option<SyncWatermarks>,
        policy: NodePolicy,
        acknowledged_seq: u64,
    },
}

#[derive(Clone, Debug, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct SignedReply {
    pub certificate: String,
    pub body: String,
}

#[cfg(test)]
#[path = "usage_tests.rs"]
mod tests;
