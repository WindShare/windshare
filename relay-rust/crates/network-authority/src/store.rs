use anyhow::Result;
use serde::{Serialize, de::DeserializeOwned};

/// Each request's synchronous policy work runs in one host-owned transaction.
pub trait Store {
    /// # Errors
    /// Propagates storage read failures.
    fn get(&self, key: &str) -> Result<Option<String>>;
    /// # Errors
    /// Propagates storage read failures.
    fn exists(&self, key: &str) -> Result<bool> {
        Ok(self.get(key)?.is_some())
    }
    /// # Errors
    /// Propagates storage write failures.
    fn put(&mut self, key: &str, value: &str) -> Result<()>;
    /// # Errors
    /// Propagates storage write failures.
    fn delete(&mut self, key: &str) -> Result<()>;
    /// Deletes an inclusive primary-key interval.
    ///
    /// # Errors
    /// Propagates storage write failures.
    fn delete_range(&mut self, start: &str, end: &str) -> Result<()>;
    /// Reclaims a bounded batch from the pending registration proof records.
    ///
    /// # Errors
    /// Propagates storage write failures.
    fn prune_registration_proofs(&mut self, kind: crate::ProofKind, now: u64) -> Result<()>;
    /// Reclaims a bounded batch of fully refilled rate-limit bucket records.
    ///
    /// # Errors
    /// Propagates storage write failures.
    fn prune_rate_limits(&mut self, now: u64) -> Result<()>;
    /// # Errors
    /// Propagates storage read failures.
    fn scan(&self, prefix: &str, limit: Option<usize>) -> Result<Vec<(String, String)>> {
        self.scan_after(prefix, None, limit)
    }
    /// # Errors
    /// Propagates storage read failures.
    fn scan_after(
        &self,
        prefix: &str,
        after: Option<&str>,
        limit: Option<usize>,
    ) -> Result<Vec<(String, String)>>;
}
pub trait Environment {
    fn now(&self) -> u64;
    /// The normalized sender of a configured delivery binding.
    ///
    /// # Errors
    /// Identifies missing or invalid configuration for the administrator.
    fn mail_sender(&self) -> Result<&str, crate::MailDisabled>;
    fn password_peppers(&self) -> &crate::PepperRing;
    /// # Errors
    /// Fails if cryptographic entropy is unavailable.
    fn random<const N: usize>(&mut self) -> Result<[u8; N]>;
}
pub fn load<T: DeserializeOwned>(store: &impl Store, key: &str) -> Result<Option<T>> {
    store
        .get(key)?
        .map(|value| Ok(serde_json::from_str(&value)?))
        .transpose()
}
pub fn save(store: &mut impl Store, key: &str, value: &impl Serialize) -> Result<()> {
    store.put(key, &serde_json::to_string(value)?)
}
pub fn key(prefix: &str, id: &[u8]) -> String {
    use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
    format!("{prefix}/{}", URL_SAFE_NO_PAD.encode(id))
}
