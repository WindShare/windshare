use super::Service;
use anyhow::{Result, anyhow, ensure};
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use serde::{Deserialize, Serialize, de::DeserializeOwned};
use std::collections::BTreeMap;
use windshare_relay_access::{
    AccountId, Issuer,
    blocks::Blocks,
    trust::{self, Generation, TrustStore},
    usage::{NodePolicy, Reply, SignedReply},
};

use super::quota::{AccountKey, Quota};

#[derive(Clone, Copy, Debug, Eq, PartialEq, Serialize, Deserialize)]
pub struct AuthorityState {
    pub generation: Generation,
    pub policy: Option<NodePolicy>,
}

impl From<Generation> for AuthorityState {
    fn from(generation: Generation) -> Self {
        Self {
            generation,
            policy: None,
        }
    }
}

impl AuthorityState {
    pub(crate) fn merge(&mut self, next: Self) -> Result<()> {
        let generation = next.generation;
        ensure!(
            generation.number != self.generation.number || generation == self.generation,
            "issuer equivocation"
        );
        if generation.number > self.generation.number {
            self.generation = generation;
        }
        if let Some(policy) = next.policy
            && self
                .policy
                .is_none_or(|previous| policy.version > previous.version)
        {
            self.policy = Some(policy);
        }
        Ok(())
    }
}

#[derive(Clone, Copy, Default)]
pub struct SettledAccounts<'a> {
    pub epoch: u64,
    pub accounts: &'a [(AccountId, u64)],
}

pub struct AccessUpdate {
    pub authority: AuthorityState,
    pub quotas: Vec<(AccountKey, Quota)>,
    pub quota_day_floor: u64,
}

pub struct AccessSnapshot {
    pub authorities: Vec<AuthorityState>,
    pub blocks: Vec<(Issuer, Blocks)>,
    pub revocations: BTreeMap<Issuer, super::RevocationState>,
    pub quotas: Vec<(AccountKey, Quota)>,
    pub quota_day_floor: u64,
}

#[derive(Clone, Default)]
pub(super) struct Authorities {
    pub(super) trusted: TrustStore,
    pub(super) policies: BTreeMap<Issuer, NodePolicy>,
}

impl Authorities {
    pub(super) fn apply(&mut self, authority: AuthorityState) -> Result<bool> {
        let generation = authority.generation;
        let issuer = generation.issuer;
        let previous = self.trusted.generation(issuer);
        if previous.is_none_or(|entry| generation.number >= entry.number) {
            self.trusted
                .remember(generation)
                .map_err(|error| anyhow!("{error:?}"))?;
        }
        if let Some(policy) = authority.policy
            && self
                .policies
                .get(&issuer)
                .is_none_or(|old| policy.version > old.version)
        {
            self.policies.insert(issuer, policy);
            return Ok(true);
        }
        Ok(previous.is_none_or(|entry| generation.number > entry.number))
    }
}

impl Service {
    pub(crate) fn restore_access(&self, snapshot: AccessSnapshot, now: u64) -> Result<()> {
        let mut state = self.write();
        for authority in snapshot.authorities {
            state.authorities.apply(authority)?;
        }
        for (issuer, blocks) in snapshot.blocks {
            state.blocks.entry(issuer).or_default().advance(blocks);
        }
        for (issuer, revocations) in snapshot.revocations {
            state
                .revocations
                .entry(issuer)
                .or_default()
                .merge(revocations);
        }
        let mut quotas_changed = state.quotas.retire_before(snapshot.quota_day_floor, now) != 0;
        for (key, quota) in snapshot.quotas {
            quotas_changed |= state.quotas.advance(key, quota, now);
        }
        if quotas_changed {
            self.bump_class_revision();
        }
        drop(state);
        self.changes.send_modify(|version| *version += 1);
        Ok(())
    }

    pub(crate) fn apply_authority(&self, authority: AuthorityState) -> Result<()> {
        let changed = self.write().authorities.apply(authority)?;
        if changed {
            self.changes.send_modify(|version| *version += 1);
        }
        Ok(())
    }

    pub(crate) fn apply_access_update(
        &self,
        mut update: AccessUpdate,
        settled: SettledAccounts<'_>,
        now: u64,
    ) -> Result<()> {
        let mut state = self.write();
        let issuer = update.authority.generation.issuer;
        let changed = state.authorities.apply(update.authority)?;
        let retired = state.quotas.retire_before(update.quota_day_floor, now);
        update
            .quotas
            .retain(|&(key, quota)| state.quotas.advance(key, quota, now));
        // Advance per-account settlement watermarks inside the same write lock so
        // stopped accounts absent from Status never lose their in-flight local spend.
        let mut settled_advanced = false;
        if settled.epoch != 0 {
            for &(account, day) in settled.accounts {
                settled_advanced |=
                    state
                        .quotas
                        .mark_settled((issuer, account), day, settled.epoch);
            }
        }
        if retired != 0 || !update.quotas.is_empty() || settled_advanced {
            self.bump_class_revision();
        }
        drop(state);
        if changed || !update.quotas.is_empty() {
            self.changes.send_modify(|version| *version += 1);
            tracing::debug!(
                event = "node_access_updated",
                issuer = ?update.authority.generation.issuer,
                generation = update.authority.generation.number,
                advanced = update.quotas.len(),
            );
            if tracing::enabled!(tracing::Level::TRACE) {
                for ((issuer, account), quota) in update.quotas {
                    tracing::trace!(
                        event = "entitlement_synced",
                        ?issuer,
                        ?account,
                        version = quota.version,
                        day = quota.day,
                        valid_until = quota.valid_until,
                        remaining_bytes = quota.balance.map(|b| b.remaining_bytes),
                        remaining_priority_seconds =
                            quota.balance.map(|b| b.remaining_priority_seconds),
                    );
                }
            }
        }
        Ok(())
    }

    pub(crate) fn generation_installed(&self, generation: Generation) -> bool {
        self.read()
            .authorities
            .trusted
            .generation(generation.issuer)
            .is_some_and(|known| known.number >= generation.number)
    }

    pub fn verify_reply<T: DeserializeOwned>(
        &self,
        signed: SignedReply,
        issuer: Issuer,
        node: [u8; 32],
        request: [u8; 16],
        now: u64,
        domain: &[u8],
    ) -> Result<(Generation, Reply<T>)> {
        let state = self.read();
        ensure!(state.active_issuers.contains(&issuer), "inactive authority");
        let mut trusted: TrustStore = state.authorities.trusted.clone();
        drop(state);
        let generation = Generation::verify(&URL_SAFE_NO_PAD.decode(signed.certificate)?, issuer)
            .map_err(|error| anyhow!("authority certificate: {error:?}"))?;
        trusted
            .accept(generation, now)
            .map_err(|error| anyhow!("authority generation: {error:?}"))?;
        let bytes = URL_SAFE_NO_PAD.decode(signed.body)?;
        let payload = trust::verify(domain, &bytes, &generation.key)
            .map_err(|error| anyhow!("authority signature: {error:?}"))?;
        let reply: Reply<T> = serde_json::from_slice(payload)?;
        ensure!(
            reply.node == node
                && reply.request == request
                && reply.issuer == issuer
                && reply.generation == generation.number,
            "authority response binding"
        );
        ensure!(
            reply.issued_at <= now.saturating_add(trust::CLOCK_SKEW),
            "authority response time"
        );
        Ok((generation, reply))
    }
}
