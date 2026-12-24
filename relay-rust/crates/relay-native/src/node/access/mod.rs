//! Local admission and entitlement decisions; authority I/O never enters a share actor.
mod admission;
mod control;
mod devices;
mod policy;
mod quota;
pub(crate) use admission::{Authorization, Bearer, Refusal, RefusalReason};
pub(crate) use control::{AccessSnapshot, AccessUpdate, AuthorityState, SettledAccounts};
use devices::CredentialIndex;
pub(crate) use devices::{BoundAccount, DeviceCredential, DeviceKeys};
pub(super) use policy::PreparedPolicy;
mod residency;
mod revocations;
pub(crate) use revocations::RevocationState;
#[cfg(test)]
#[path = "access_tests.rs"]
mod tests;
pub use policy::{Policy, TrustedIssuer};
use quota::Quotas;
pub(crate) use quota::{AccountKey, Quota, QuotaBalance};
pub(crate) use residency::Residency;
use windshare_relay_access::usage::{Admission, NodePolicy};

use std::{
    collections::{BTreeMap, BTreeSet},
    sync::{
        Arc, Mutex, RwLock, RwLockReadGuard, RwLockWriteGuard,
        atomic::{AtomicU64, Ordering},
    },
};
use tokio::sync::watch;
use windshare_relay_access::{
    AccountId, Attribution, Issuer,
    blocks::Blocks,
    entitlement::{Allowance, Class, DAY_SECONDS, Entitlement},
    trust::Generation,
};
use windshare_relay_core::identifiers::ShareId;

#[derive(Clone, Debug, Eq, PartialEq)]
pub(super) struct ResidentSnapshot {
    pub applied_policy_version: u64,
    pub resident_shares: u64,
    pub resident_accounts: BTreeSet<AccountId>,
}

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub(super) enum NodeAdmission {
    Accepting,
    Draining,
    AuthorityDisabled,
    ContributionDisabled,
}

#[derive(Clone, Copy, Eq, PartialEq)]
pub(crate) struct PublicAccess {
    pub anonymous: bool,
    pub login: Option<Generation>,
}

#[derive(Clone, Copy)]
pub(super) enum SchedulingPolicy {
    Fixed(Class),
    Account {
        issuer: Issuer,
        account: AccountId,
        quota: Option<Quota>,
        settled_epoch: u64,
    },
}

impl SchedulingPolicy {
    pub(super) fn class(self, now: u64) -> (Class, Option<Allowance>) {
        match self {
            Self::Fixed(class) => (class, None),
            Self::Account { quota, .. } => {
                let allowance = quota.map_or(Allowance::Stale, |snapshot| snapshot.allowance(now));
                (Entitlement::class(allowance), Some(allowance))
            }
        }
    }
}

#[derive(Clone)]
pub(crate) struct Service {
    // Read-mostly access checks (including concurrent frame submission) share
    // this lock while policy, block, revocation, quota, and residency mutations fence them.
    state: Arc<RwLock<State>>,
    // Serializes the writers of the effective credential index, including policy reloads.
    devices: Arc<Mutex<DeviceKeys>>,
    // Couples each durable cursor commit to its in-memory update without blocking quota writers.
    revocation_writer: Arc<Mutex<()>>,
    changes: watch::Sender<u64>,
    // Monotonic invalidation token for the governor's cached lane classes; kept
    // separate from `changes` so ticket admissions do not wake all share actors.
    class_revision: Arc<AtomicU64>,
}

struct State {
    policy: Arc<Policy>,
    authorities: control::Authorities,
    controller: Option<Issuer>,
    login_issuer: Option<Issuer>,
    active_issuers: std::collections::BTreeSet<Issuer>,
    credentials: Arc<CredentialIndex>,
    quotas: Quotas,
    blocks: BTreeMap<Issuer, Blocks>,
    revocations: BTreeMap<Issuer, RevocationState>,
    residents: BTreeMap<ShareId, residency::Resident>,
}

impl Default for Service {
    fn default() -> Self {
        Self {
            state: Arc::new(RwLock::new(State {
                policy: Arc::default(),
                authorities: control::Authorities::default(),
                controller: None,
                login_issuer: None,
                active_issuers: std::collections::BTreeSet::new(),
                credentials: Arc::default(),
                quotas: Quotas::default(),
                blocks: BTreeMap::new(),
                revocations: BTreeMap::new(),
                residents: BTreeMap::new(),
            })),
            devices: Arc::default(),
            revocation_writer: Arc::default(),
            changes: watch::channel(0).0,
            class_revision: Arc::default(),
        }
    }
}

#[derive(Default)]
pub(super) struct QuotaPruning {
    day: u64,
    pruned: usize,
}

impl QuotaPruning {
    pub(super) fn log(self) {
        if self.pruned != 0 {
            tracing::debug!(
                event = "runtime_quotas_pruned",
                day = self.day,
                pruned = self.pruned
            );
        }
    }
}

impl Service {
    fn read(&self) -> RwLockReadGuard<'_, State> {
        self.state.read().expect("node access state")
    }

    fn write(&self) -> RwLockWriteGuard<'_, State> {
        self.state.write().expect("node access state")
    }

    #[cfg(test)]
    pub fn set_controller(&self, issuer: Option<Issuer>) {
        self.write().controller = issuer;
    }

    /// Authority updates and device-login capabilities can change independently
    /// of node configuration. Publish them from the same policy observation.
    pub(crate) fn public_access(&self, now: u64) -> Option<PublicAccess> {
        let state = self.read();
        if state.admission() != NodeAdmission::Accepting {
            return None;
        }
        let login = state
            .controller
            .filter(|issuer| state.login_issuer == Some(*issuer))
            .and_then(|issuer| state.authorities.trusted.generation(issuer))
            .filter(|generation| generation.usable(now));
        Some(PublicAccess {
            anonymous: state.policy_allows_anonymous(),
            login,
        })
    }

    // Recovery actors may still be starting at the first heartbeat. Merge by
    // share before counting so restored and live views cannot double count.
    pub(super) fn resident_snapshot(
        &self,
        issuer: Issuer,
        mut durable: BTreeMap<ShareId, Attribution>,
    ) -> ResidentSnapshot {
        let state = self.read();
        for (&share, resident) in &state.residents {
            durable
                .entry(share)
                .or_insert_with(|| resident.attribution());
        }
        let applied_policy_version = state
            .authorities
            .policies
            .get(&issuer)
            .map_or(0, |p| p.version);
        drop(state);
        let resident_shares = durable.len() as u64;
        let resident_accounts = durable
            .into_values()
            .filter_map(|attribution| match attribution {
                Attribution::Account {
                    issuer: account_issuer,
                    account,
                    ..
                } if account_issuer == issuer && account != [0; 16] => Some(account),
                _ => None,
            })
            .collect();
        ResidentSnapshot {
            applied_policy_version,
            resident_shares,
            resident_accounts,
        }
    }

    pub(crate) fn public_connections(&self) -> usize {
        self.read().policy.public_connections
    }

    pub fn share_limit(&self, tier: crate::connection::CapacityTier) -> usize {
        self.read().share_limit(tier)
    }

    pub(super) fn class_revision(&self) -> u64 {
        self.class_revision.load(Ordering::Acquire)
    }

    pub(super) fn bump_class_revision(&self) {
        self.class_revision.fetch_add(1, Ordering::Release);
    }

    pub fn changes(&self) -> watch::Receiver<u64> {
        self.changes.subscribe()
    }

    pub fn with_forwarding<T>(
        &self,
        share: ShareId,
        attribution: Attribution,
        forward: impl FnOnce() -> T,
    ) -> Option<T> {
        let state = self.read();
        if state.denied(share, attribution) {
            return None;
        }
        let result = forward();
        drop(state);
        Some(result)
    }

    pub fn allowed(&self, share: ShareId, attribution: Attribution) -> bool {
        !self.read().denied(share, attribution)
    }

    pub(crate) fn is_owner(&self, attribution: Attribution) -> bool {
        self.read().owner(attribution)
    }

    pub(super) fn classifier(&self) -> impl Fn(Attribution) -> SchedulingPolicy + '_ {
        let state = self.read();
        move |attribution| state.scheduling_policy(attribution)
    }

    #[cfg(test)]
    pub fn class(&self, attribution: Attribution, now: u64) -> (Class, Option<Allowance>) {
        self.classifier()(attribution).class(now)
    }

    pub(crate) fn allowance(&self, issuer: Issuer, account: AccountId, now: u64) -> Allowance {
        self.read().quotas.allowance((issuer, account), now)
    }

    pub(super) fn unsettled_accounts(
        &self,
        issuer: Issuer,
        day: u64,
        debits: Vec<(AccountId, u64)>,
    ) -> Vec<AccountId> {
        let state = self.read();
        debits
            .into_iter()
            .filter_map(|(account, epoch)| {
                let (quota, settled) = state.quotas.scheduling_state((issuer, account));
                let covered = quota.is_some_and(|q| q.day == day) && epoch <= settled;
                (!covered).then_some(account)
            })
            .collect()
    }

    pub(super) fn priority_baseline(
        &self,
        issuer: Issuer,
        account: AccountId,
        day: u64,
        now: u64,
    ) -> Option<(u64, u64)> {
        let snapshot = self.read().quotas.snapshot((issuer, account))?;
        (snapshot.day == day && snapshot.allowance(now) != Allowance::Stale)
            .then_some(snapshot.balance)
            .flatten()
            .map(|balance| (snapshot.version, balance.remaining_priority_seconds))
    }

    pub fn refresh(&self, issuer: Issuer, account: AccountId, next: Entitlement, now: u64) -> bool {
        let mut state = self.write();
        let changed = state
            .quotas
            .advance((issuer, account), Quota::from_snapshot(next, now), now);
        if changed {
            self.bump_class_revision();
        }
        drop(state);
        if changed {
            self.changes.send_modify(|version| *version += 1);
            tracing::info!(
                event = "entitlement_refreshed",
                ?issuer,
                ?account,
                version = next.version,
                day = next.day,
                valid_until = next.valid_until,
                remaining_bytes = next.remaining_bytes,
                remaining_priority_seconds = next.remaining_priority_seconds
            );
        }
        changed
    }

    pub(super) fn expire_quotas(&self, now: u64) -> QuotaPruning {
        let day = now / DAY_SECONDS;
        // Skip the exclusive lock on the 1s scheduler tick when no quota deadline is due.
        if !self.read().quotas.needs_retire(day, now) {
            return QuotaPruning::default();
        }
        QuotaPruning {
            day,
            pruned: self.write().quotas.retire_before(day, now),
        }
    }

    pub fn block_version(&self, issuer: Issuer) -> u64 {
        self.read()
            .blocks
            .get(&issuer)
            .map_or(0, |value| value.version)
    }

    pub fn apply_blocks(&self, issuer: Issuer, next: Blocks) -> bool {
        let mut state = self.write();
        let version = next.version;
        let changed = state.blocks.entry(issuer).or_default().advance(next);
        drop(state);
        if changed {
            self.changes.send_modify(|value| *value += 1);
            tracing::warn!(event = "access_blocks_updated", ?issuer, version);
        }
        changed
    }

    pub fn share_blocked(&self, share: ShareId) -> bool {
        self.read().share_blocked(share)
    }
}

impl State {
    fn share_blocked(&self, share: ShareId) -> bool {
        self.blocks
            .values()
            .any(|blocks| blocks.shares.contains(share.as_bytes()))
    }

    fn share_limit(&self, tier: crate::connection::CapacityTier) -> usize {
        use crate::connection::CapacityTier;
        let public = crate::config::MAX_RESIDENT_SHARES - self.policy.owner_reserved_shares;
        match tier {
            CapacityTier::Owner => crate::config::MAX_RESIDENT_SHARES,
            CapacityTier::Standard => public,
            CapacityTier::Anonymous => public - public / policy::STANDARD_CAPACITY_DIVISOR,
        }
    }

    fn controller_policy(&self) -> Option<&NodePolicy> {
        self.controller
            .filter(|i| self.active_issuers.contains(i))
            .and_then(|i| self.authorities.policies.get(&i))
    }

    fn admission(&self) -> NodeAdmission {
        match (self.controller, self.controller_policy()) {
            (_, Some(policy)) => match policy.admission {
                Admission::Accepting => NodeAdmission::Accepting,
                Admission::Draining => NodeAdmission::Draining,
                Admission::Disabled => NodeAdmission::AuthorityDisabled,
            },
            // An official install needs its first signed approval before admitting users.
            (Some(_), None) => NodeAdmission::Draining,
            (None, None) if self.policy.contributing => NodeAdmission::Accepting,
            (None, None) => NodeAdmission::ContributionDisabled,
        }
    }

    fn anonymous(&self) -> bool {
        self.admission() == NodeAdmission::Accepting && self.policy_allows_anonymous()
    }

    fn policy_allows_anonymous(&self) -> bool {
        self.controller_policy()
            .map_or(self.policy.anonymous, |p| p.anonymous)
    }

    fn scheduling_policy(&self, attribution: Attribution) -> SchedulingPolicy {
        match attribution {
            Attribution::Credential { .. } if self.owner(attribution) => {
                SchedulingPolicy::Fixed(Class::Owner)
            }
            Attribution::Credential { .. } => SchedulingPolicy::Fixed(Class::Priority),
            Attribution::Anonymous => SchedulingPolicy::Fixed(Class::Lowest),
            Attribution::Account {
                issuer, account, ..
            } => {
                let (quota, settled_epoch) = self.quotas.scheduling_state((issuer, account));
                SchedulingPolicy::Account {
                    issuer,
                    account,
                    quota,
                    settled_epoch,
                }
            }
        }
    }

    pub(super) fn denial_reason(
        &self,
        share: ShareId,
        attribution: Attribution,
    ) -> Option<RefusalReason> {
        match self.admission() {
            NodeAdmission::AuthorityDisabled => {
                return Some(RefusalReason::NodePublicDisabled);
            }
            // Self-hosted contribution opt-out stops public callers (anonymous and
            // external account tickets) without disconnecting local owner or service keys.
            NodeAdmission::ContributionDisabled
                if !matches!(attribution, Attribution::Credential { .. }) =>
            {
                return Some(RefusalReason::NodePublicDisabled);
            }
            NodeAdmission::Accepting
            | NodeAdmission::Draining
            | NodeAdmission::ContributionDisabled => {}
        }
        let local_key = self.local_credential(attribution);
        if local_key.is_some_and(|id| !self.credentials.active(id)) {
            return Some(RefusalReason::CredentialInactive);
        }
        if matches!(attribution, Attribution::Account { issuer, .. } if !self.active_issuers.contains(&issuer))
        {
            return Some(RefusalReason::IssuerInactive);
        }
        if self.share_blocked(share) {
            return Some(RefusalReason::ShareBlocked);
        }
        if let Attribution::Account {
            issuer,
            account,
            credential,
        } = attribution
        {
            if self
                .blocks
                .get(&issuer)
                .is_some_and(|blocks| blocks.accounts.contains(&account))
            {
                return Some(RefusalReason::AccountBlocked);
            }
            // Bound local credentials have their own lifecycle, independent of ticket IDs.
            if local_key.is_none()
                && self
                    .revocations
                    .get(&issuer)
                    .is_some_and(|log| log.credentials.contains_key(&credential))
            {
                return Some(RefusalReason::CredentialRevoked);
            }
        }
        None
    }

    fn denied(&self, share: ShareId, attribution: Attribution) -> bool {
        self.denial_reason(share, attribution).is_some()
    }

    fn owner(&self, attribution: Attribution) -> bool {
        matches!(attribution, Attribution::Credential { principal, .. } if self.policy.owner_principals.contains(&principal))
    }

    fn tier_for(&self, attribution: Attribution) -> crate::connection::CapacityTier {
        use crate::connection::CapacityTier;
        if self.owner(attribution) {
            CapacityTier::Owner
        } else if matches!(attribution, Attribution::Anonymous) {
            CapacityTier::Anonymous
        } else {
            CapacityTier::Standard
        }
    }
}
