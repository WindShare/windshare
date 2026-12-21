#[cfg(test)]
#[path = "devices_tests.rs"]
mod tests;

use super::Service;
use std::{
    collections::BTreeMap,
    ops::Bound,
    sync::{Arc, Mutex, MutexGuard},
};
use windshare_relay_access::{
    AccountId, Credential, CredentialId, CredentialState, Digest, Issuer, trust::Generation,
};

#[derive(Clone, Copy, PartialEq, Eq)]
pub struct BoundAccount {
    pub issuer: Issuer,
    pub account: AccountId,
}

pub struct DeviceCredential {
    pub key: Credential,
    pub account: Option<BoundAccount>,
}

#[derive(Default)]
pub struct DeviceKeys(pub Vec<DeviceCredential>);

pub(super) struct CredentialEntry {
    pub value: Credential,
    // Both indexes observe registrations made while a replacement index is built.
    last_use: Arc<Mutex<Option<u64>>>,
}

impl CredentialEntry {
    fn new(mut value: Credential, previous: Option<&Self>) -> Self {
        let last_use = match previous {
            Some(previous) => {
                value.last_used_at = value.last_used_at.max(previous.value.last_used_at);
                Arc::clone(&previous.last_use)
            }
            None => Arc::new(Mutex::new(None)),
        };
        Self { value, last_use }
    }

    pub(super) fn record_use(&self, now: u64) {
        let mut last_use = self.last_use.lock().expect("credential use");
        *last_use = (*last_use).max(Some(now));
    }

    fn snapshot(&self) -> Credential {
        let last_use = *self.last_use.lock().expect("credential use");
        let mut credential = self.value.clone();
        credential.last_used_at = credential.last_used_at.max(last_use);
        credential
    }
}

#[derive(Default)]
pub(super) struct CredentialIndex {
    entries: Vec<CredentialEntry>,
    by_id: BTreeMap<CredentialId, usize>,
    by_digest: BTreeMap<[u8; 32], usize>,
    accounts: BTreeMap<CredentialId, BoundAccount>,
    inventory: CredentialInventory,
}

// Admission and the console share one published snapshot. Only a collision
// needs a second entry, since the policy can mask the record consuming a slot.
#[derive(Default)]
struct CredentialInventory {
    by_id: BTreeMap<CredentialId, usize>,
    active: Vec<usize>,
    revoked: BTreeMap<(u64, CredentialId), usize>,
}

impl CredentialInventory {
    fn insert(&mut self, entry: usize, key: &Credential) {
        self.by_id.insert(key.id, entry);
        match key.state {
            CredentialState::Active => self.active.push(entry),
            CredentialState::Revoked { at } => {
                self.revoked.insert((at, key.id), entry);
            }
        }
    }
}

impl CredentialIndex {
    pub(super) fn build(configured: &[Credential], devices: &DeviceKeys, previous: &Self) -> Self {
        let mut index = Self::default();
        for credential in configured {
            index.insert(credential.clone(), previous);
        }
        let mut configured_only = vec![true; configured.len()];
        for device in &devices.0 {
            let key = &device.key;
            if let Some(account) = device.account {
                index.accounts.insert(key.id, account);
            }
            let by_id = index.by_id.get(&key.id).copied();
            let by_digest = index.by_digest.get(&key.digest.0).copied();
            // Either the configured identifier or the key material can survive a reload.
            for entry in by_id.into_iter().chain(by_digest) {
                if let Some(standalone) = configured_only.get_mut(entry) {
                    *standalone = false;
                }
                if matches!(key.state, CredentialState::Revoked { .. }) {
                    index.entries[entry].value.state = key.state;
                }
            }
            if by_id.is_none() && by_digest.is_none() {
                index.insert(key.clone(), previous);
            }
        }
        for (entry, &standalone) in configured_only.iter().enumerate() {
            let key = &index.entries[entry].value;
            if standalone
                && index.by_id[&key.id] == entry
                && index.by_digest[&key.digest.0] == entry
            {
                index.inventory.insert(entry, key);
            }
        }
        for device in &devices.0 {
            let key = &device.key;
            let entry = index.stored_entry(key, configured.len(), previous);
            index.inventory.insert(entry, key);
        }
        index
    }

    fn stored_entry(
        &mut self,
        key: &Credential,
        configured_count: usize,
        previous: &Self,
    ) -> usize {
        if let Some(&entry) = self.by_id.get(&key.id)
            && entry >= configured_count
            && self.entries[entry].value.state == key.state
        {
            return entry;
        }

        // A configuration override or an earlier revocation of its copy can
        // mask an issuance that still occupies a slot. Only share use of the
        // same key material, even when a different key reuses the identifier.
        let usage = self.get(key.digest).or_else(|| previous.usage_for(key));
        let entry = CredentialEntry::new(key.clone(), usage);
        tracing::trace!(
            event = "credential_inventory_overlap",
            credential_id = ?key.id,
            source = ?key.source,
            matches_id = self.by_id.contains_key(&key.id),
            matches_digest = self.by_digest.contains_key(&key.digest.0),
        );
        let slot = self.entries.len();
        self.entries.push(entry);
        slot
    }

    fn insert(&mut self, credential: Credential, previous: &Self) {
        let index = self.entries.len();
        self.by_id.entry(credential.id).or_insert(index);
        self.by_digest.entry(credential.digest.0).or_insert(index);
        let usage = previous.usage_for(&credential);
        self.entries.push(CredentialEntry::new(credential, usage));
    }

    fn usage_for(&self, key: &Credential) -> Option<&CredentialEntry> {
        self.get(key.digest).or_else(|| {
            self.managed(key.id)
                .filter(|entry| entry.value.digest == key.digest)
        })
    }

    fn managed(&self, id: CredentialId) -> Option<&CredentialEntry> {
        self.inventory
            .by_id
            .get(&id)
            .map(|&entry| &self.entries[entry])
    }

    fn by_id(&self, id: CredentialId) -> Option<&CredentialEntry> {
        self.by_id.get(&id).map(|&index| &self.entries[index])
    }

    pub(super) fn active(&self, id: CredentialId) -> bool {
        self.by_id(id)
            .is_some_and(|entry| entry.value.state == CredentialState::Active)
    }

    pub(super) fn account(&self, id: CredentialId) -> Option<BoundAccount> {
        self.accounts.get(&id).copied()
    }

    pub(super) fn get(&self, digest: Digest) -> Option<&CredentialEntry> {
        self.by_digest
            .get(&digest.0)
            .map(|&index| &self.entries[index])
    }

    fn active_inventory(&self) -> impl Iterator<Item = &CredentialEntry> {
        self.inventory
            .active
            .iter()
            .map(|&entry| &self.entries[entry])
    }

    fn revoked_before(
        &self,
        after: Option<(u64, CredentialId)>,
    ) -> impl Iterator<Item = &CredentialEntry> {
        let before = after.map_or(Bound::Unbounded, Bound::Excluded);
        self.inventory
            .revoked
            .range((Bound::Unbounded, before))
            .rev()
            .map(|(_, &entry)| &self.entries[entry])
    }
}

impl Service {
    pub(crate) fn observe_device_login(&self, issuer: Issuer, supported: bool) {
        let mut state = self.write();
        if state.controller == Some(issuer) {
            state.login_issuer = supported.then_some(issuer);
        }
    }

    pub(crate) fn login_generation(&self, issuer: Issuer, now: u64) -> Option<Generation> {
        let state = self.read();
        if state.login_issuer != Some(issuer)
            || state.controller != Some(issuer)
            || !state.active_issuers.contains(&issuer)
            || !state
                .authorities
                .policies
                .get(&issuer)
                .is_some_and(|policy| policy.admission == super::Admission::Accepting)
        {
            return None;
        }
        state
            .authorities
            .trusted
            .generation(issuer)
            .filter(|generation| generation.usable(now))
    }

    pub(crate) fn restore_devices(&self, restored: DeviceKeys) {
        let mut devices = self.devices.lock().expect("credential writer");
        *devices = restored;
        self.publish_credentials(devices);
    }

    pub(crate) fn apply_device(&self, device: DeviceCredential) {
        let id = device.key.id;
        let mut devices = self.devices.lock().expect("credential writer");
        // Preserve the same order as the durable inventory when a key is overwritten.
        match devices.0.iter_mut().find(|entry| entry.key.id == id) {
            Some(entry) => *entry = device,
            None => devices.0.push(device),
        }
        self.publish_credentials(devices);
    }

    fn publish_credentials(&self, devices: MutexGuard<'_, DeviceKeys>) {
        let (policy, previous) = self.credential_snapshot();
        let next = Arc::new(CredentialIndex::build(
            &policy.credentials,
            &devices,
            &previous,
        ));
        self.write().credentials = next;
        drop(devices);
        self.changes.send_modify(|version| *version += 1);
    }

    pub(crate) fn credential_by_id(&self, id: CredentialId) -> Option<Credential> {
        self.credential_index()
            .by_id(id)
            .map(CredentialEntry::snapshot)
    }

    pub(crate) fn managed_credential(&self, id: CredentialId) -> Option<Credential> {
        self.credential_index()
            .managed(id)
            .map(CredentialEntry::snapshot)
    }

    pub(crate) fn active_credentials(&self) -> Vec<Credential> {
        self.credential_index()
            .active_inventory()
            .map(CredentialEntry::snapshot)
            .collect()
    }

    pub(crate) fn revoked_credentials(
        &self,
        after: Option<(u64, CredentialId)>,
        limit: usize,
    ) -> Vec<Credential> {
        self.credential_index()
            .revoked_before(after)
            .take(limit)
            .map(CredentialEntry::snapshot)
            .collect()
    }

    fn credential_index(&self) -> Arc<CredentialIndex> {
        Arc::clone(&self.read().credentials)
    }

    pub(super) fn credential_snapshot(&self) -> (Arc<super::Policy>, Arc<CredentialIndex>) {
        let state = self.read();
        (Arc::clone(&state.policy), Arc::clone(&state.credentials))
    }
}
