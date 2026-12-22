use super::{Service, State};
use anyhow::{Result, anyhow, ensure};
use std::collections::{BTreeMap, BTreeSet};
use windshare_relay_access::{Attribution, CredentialId, Issuer};
use windshare_relay_core::identifiers::ShareId;

type Key = (Issuer, CredentialId);
type Inventory = BTreeMap<ShareId, Attribution>;

#[derive(Default, Debug, Eq, PartialEq)]
pub struct RevocationState {
    pub seq: u64,
    pub credentials: BTreeMap<CredentialId, u64>,
}

impl RevocationState {
    pub(crate) fn merge(&mut self, next: Self) {
        self.seq = self.seq.max(next.seq);
        for (id, expiry) in next.credentials {
            let previous = self.credentials.entry(id).or_default();
            *previous = (*previous).max(expiry);
        }
    }
}

impl State {
    fn ticket_key(&self, attribution: Attribution) -> Option<Key> {
        match attribution {
            Attribution::Account {
                issuer, credential, ..
            } if credential != [0; 16] && self.local_credential(attribution).is_none() => {
                Some((issuer, credential))
            }
            _ => None,
        }
    }

    fn resident_tickets(&self, durable: Inventory) -> impl Iterator<Item = Key> + '_ {
        durable
            .into_values()
            .chain(
                self.residents
                    .values()
                    .map(super::residency::Resident::attribution),
            )
            .filter_map(|attribution| self.ticket_key(attribution))
    }
}

impl Service {
    pub(crate) fn revocation_seq(&self, issuer: Issuer) -> u64 {
        self.read()
            .revocations
            .get(&issuer)
            .map_or(0, |state| state.seq)
    }

    pub(crate) fn resident_credentials(
        &self,
        issuer: Issuer,
        durable: Inventory,
    ) -> BTreeSet<CredentialId> {
        self.read()
            .resident_tickets(durable)
            .filter_map(|(actual, id)| (actual == issuer).then_some(id))
            .collect()
    }

    pub(crate) fn apply_revocations(
        &self,
        issuer: Issuer,
        page: RevocationState,
        persist: impl FnOnce(&RevocationState) -> Result<()>,
    ) -> Result<bool> {
        let _writer = self
            .revocation_writer
            .lock()
            .map_err(|_| anyhow!("revocation lock"))?;
        ensure!(
            page.seq > self.revocation_seq(issuer),
            "revocation cursor did not advance"
        );
        persist(&page)?;
        let mut state = self.write();
        let affected = !page.credentials.is_empty()
            && state.residents.values().any(|resident| {
                state
                    .ticket_key(resident.attribution())
                    .is_some_and(|(actual, id)| {
                        actual == issuer && page.credentials.contains_key(&id)
                    })
            });
        state.revocations.entry(issuer).or_default().merge(page);
        drop(state);
        if affected {
            self.changes.send_modify(|version| *version += 1);
        }
        Ok(affected)
    }

    pub(crate) fn has_expired_revocations(&self, now: u64) -> bool {
        self.read()
            .revocations
            .values()
            .any(|log| log.credentials.values().any(|&at| at <= now))
    }

    pub(crate) fn expired_unprotected_revocations(
        &self,
        now: u64,
        durable: Inventory,
    ) -> (Vec<Key>, usize) {
        let state = self.read();
        let protected: BTreeSet<_> = state.resident_tickets(durable).collect();
        let mut expired = Vec::new();
        let mut retained = 0;
        for (&issuer, log) in &state.revocations {
            for (&id, &at) in &log.credentials {
                if at <= now {
                    if protected.contains(&(issuer, id)) {
                        retained += 1;
                    } else {
                        expired.push((issuer, id));
                    }
                }
            }
        }
        drop(state);
        (expired, retained)
    }

    pub(crate) fn prune_revocations(
        &self,
        now: u64,
        inventory: impl FnOnce() -> Inventory,
        delete: impl FnOnce(&[Key]) -> Result<()>,
    ) -> Result<()> {
        let _writer = self
            .revocation_writer
            .lock()
            .map_err(|_| anyhow!("revocation lock"))?;
        // The preflight can race a renewal or a recovered share becoming resident.
        let (expired, protected) = self.expired_unprotected_revocations(now, inventory());
        if expired.is_empty() {
            return Ok(());
        }
        delete(&expired)?;
        let mut state = self.write();
        for &(issuer, id) in &expired {
            if let Some(log) = state.revocations.get_mut(&issuer)
                && log.credentials.get(&id).is_some_and(|&at| at <= now)
            {
                log.credentials.remove(&id);
            }
        }
        drop(state);
        tracing::info!(
            event = "local_revocations_pruned",
            pruned = expired.len(),
            protected
        );
        Ok(())
    }
}
