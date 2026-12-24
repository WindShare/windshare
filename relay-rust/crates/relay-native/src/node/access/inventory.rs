use super::{
    Service, State,
    residency::{ResidentRefusals, anonymous_source_limit},
};
use crate::connection::CapacityTier;
use std::{
    collections::{BTreeMap, BTreeSet},
    sync::Arc,
};
use windshare_relay_access::{AccountId, Attribution, Issuer};
use windshare_relay_core::identifiers::ShareId;

type Inventory = BTreeMap<ShareId, Attribution>;

pub(in crate::node) struct ResidentSnapshot {
    pub applied_policy_version: u64,
    pub resident_shares: u64,
    pub resident_accounts: BTreeSet<AccountId>,
}

#[derive(Default)]
pub(in crate::node) struct ResidentLoad {
    pub limit: usize,
    pub standard_limit: usize,
    pub anonymous_limit: usize,
    pub anonymous_source_limit: usize,
    pub principal_limit: usize,
    pub refusals: ResidentRefusals,
    pub owner: usize,
    pub credential: usize,
    pub account: usize,
    pub anonymous: usize,
}

impl ResidentLoad {
    pub const fn public(&self) -> usize {
        self.credential + self.account + self.anonymous
    }

    pub const fn total(&self) -> usize {
        self.owner + self.public()
    }
}

impl State {
    // Committed shares survive actor rebuilds, while reservations precede commit.
    // Both maps are ordered by ShareId. Copy only the missing leases under the
    // admission lock so classification and account sorting can run without it.
    fn resident_attributions(
        &self,
        durable: Inventory,
    ) -> impl Iterator<Item = (ShareId, Attribution)> + use<> {
        let mut committed = durable.keys();
        let mut next = committed.next();
        let mut pending = Vec::new();
        for (share, resident) in &self.residents {
            while next.is_some_and(|id| id < share) {
                next = committed.next();
            }
            if next != Some(share) {
                pending.push((*share, resident.attribution()));
            }
        }
        durable.into_iter().chain(pending)
    }
}

impl Service {
    pub(in crate::node) fn resident_snapshot(
        &self,
        issuer: Issuer,
        durable: Inventory,
    ) -> ResidentSnapshot {
        let state = self.read();
        let residents = state.resident_attributions(durable);
        let applied_policy_version = state
            .authorities
            .policies
            .get(&issuer)
            .map_or(0, |p| p.version);
        drop(state);

        let mut resident_shares = 0;
        let mut resident_accounts = BTreeSet::new();
        for (_, attribution) in residents {
            resident_shares += 1;
            if let Attribution::Account {
                issuer: actual,
                account,
                ..
            } = attribution
                && actual == issuer
                && account != [0; 16]
            {
                resident_accounts.insert(account);
            }
        }
        ResidentSnapshot {
            applied_policy_version,
            resident_shares,
            resident_accounts,
        }
    }

    pub(in crate::node) fn resident_load(
        &self,
        durable: Inventory,
        mut observe_tier: impl FnMut(ShareId, CapacityTier),
    ) -> ResidentLoad {
        let state = self.read();
        let residents = state.resident_attributions(durable);
        let policy = Arc::clone(&state.policy);
        let anonymous_limit = state.share_limit(CapacityTier::Anonymous);
        let mut load = ResidentLoad {
            limit: state.share_limit(CapacityTier::Owner),
            standard_limit: state.share_limit(CapacityTier::Standard),
            anonymous_limit,
            anonymous_source_limit: anonymous_source_limit(anonymous_limit),
            principal_limit: policy.shares_per_principal,
            refusals: state.resident_refusals,
            ..ResidentLoad::default()
        };
        drop(state);

        // Use one policy revision for both views even if the owner list changes mid-scan.
        for (share, attribution) in residents {
            let tier = policy.tier_for(attribution);
            observe_tier(share, tier);
            match attribution {
                Attribution::Credential { .. } if tier == CapacityTier::Owner => load.owner += 1,
                Attribution::Credential { .. } => load.credential += 1,
                Attribution::Account { .. } => load.account += 1,
                Attribution::Anonymous => load.anonymous += 1,
            }
        }
        load
    }
}
