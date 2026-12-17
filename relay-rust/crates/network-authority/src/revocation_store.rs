use crate::{
    Authority, Environment, Store,
    store::{load, save},
};
use anyhow::{Result, anyhow};
use serde::{Deserialize, Serialize};
use windshare_relay_access::{
    CredentialId,
    revocations::{PAGE_ENTRIES, RevocationBody, RevocationResult, RevokedCredential},
    ticket::TICKET_LIFETIME,
    trust::CLOCK_SKEW,
};

const LOG: &str = "revocation/";
const META: &str = "revocation-meta";
const REVOCATION_RETENTION: u64 = 48 * 60 * 60;
const WRITE_BATCH: usize = 64;
const MAINTENANCE_BATCH: usize = 2048;

// Anything older can only be used by a resident share, covered by Check.
const _: () = assert!(REVOCATION_RETENTION > TICKET_LIFETIME + CLOCK_SKEW);

#[derive(Default, Serialize, Deserialize)]
struct LogMeta {
    head_seq: u64,
    floor_seq: u64,
    max_expiry: u64,
    next_expiry: Option<u64>,
}

fn entry_key(seq: u64) -> String {
    format!("{LOG}{seq:020}")
}

impl LogMeta {
    fn read(store: &impl Store) -> Result<Self> {
        Ok(load(store, META)?.unwrap_or_default())
    }

    fn prune(&mut self, store: &mut impl Store, now: u64, batch: usize) -> Result<bool> {
        if self.next_expiry.is_none_or(|at| at > now) {
            return Ok(false);
        }
        let mut rows = store
            .scan(LOG, Some(batch + 1))?
            .into_iter()
            .map(|(_, value)| serde_json::from_str::<RevokedCredential>(&value));
        let mut deleted = 0;
        self.next_expiry = None;
        for entry in &mut rows {
            let entry = entry?;
            if deleted == batch || entry.expires_at > now {
                self.next_expiry = Some(entry.expires_at);
                break;
            }
            self.floor_seq = entry.seq;
            deleted += 1;
        }
        if deleted > 0 {
            store.delete_range(LOG, &entry_key(self.floor_seq))?;
            tracing::info!(
                event = "revocation_log_pruned",
                deleted,
                floor_seq = self.floor_seq
            );
        }
        Ok(true)
    }
}

impl<R: Store, E: Environment> Authority<R, E> {
    pub(crate) fn revocation_seq(&self) -> Result<u64> {
        Ok(LogMeta::read(&self.store)?.head_seq)
    }

    pub(crate) fn append_revocation(
        &mut self,
        credential: CredentialId,
    ) -> Result<RevokedCredential> {
        let now = self.environment.now();
        let mut meta = LogMeta::read(&self.store)?;
        meta.prune(&mut self.store, now, WRITE_BATCH)?;
        meta.head_seq = meta
            .head_seq
            .checked_add(1)
            .ok_or_else(|| anyhow!("revocation sequence exhausted"))?;
        // Preserve prefix expiry even if the authority clock moves backwards.
        meta.max_expiry = meta
            .max_expiry
            .max(now.saturating_add(REVOCATION_RETENTION));
        meta.next_expiry.get_or_insert(meta.max_expiry);
        let entry = RevokedCredential {
            seq: meta.head_seq,
            credential,
            expires_at: meta.max_expiry,
        };
        save(&mut self.store, &entry_key(entry.seq), &entry)?;
        save(&mut self.store, META, &meta)?;
        Ok(entry)
    }

    /// # Errors
    /// Propagates storage failures so the host rolls back both rows and metadata.
    pub fn prune_revocation_log(&mut self) -> Result<()> {
        let mut meta = LogMeta::read(&self.store)?;
        if meta.prune(&mut self.store, self.environment.now(), MAINTENANCE_BATCH)? {
            save(&mut self.store, META, &meta)?;
        }
        Ok(())
    }

    pub(crate) fn revocation_result(
        &self,
        node: [u8; 32],
        body: RevocationBody,
    ) -> Result<RevocationResult> {
        match body {
            RevocationBody::Pull { since_seq } => {
                let meta = LogMeta::read(&self.store)?;
                if since_seq < meta.floor_seq {
                    return Ok(RevocationResult::Gap {
                        floor_seq: meta.floor_seq,
                        head_seq: meta.head_seq,
                    });
                }
                let rows = self.store.scan_after(
                    LOG,
                    Some(&entry_key(since_seq)),
                    Some(PAGE_ENTRIES + 1),
                )?;
                let more = rows.len() > PAGE_ENTRIES;
                let entries = rows
                    .into_iter()
                    .take(PAGE_ENTRIES)
                    .map(|(_, value)| serde_json::from_str(&value))
                    .collect::<serde_json::Result<_>>()?;
                Ok(RevocationResult::Page { entries, more })
            }
            RevocationBody::Check { credentials } => {
                let mut revoked = Vec::new();
                for &id in &credentials {
                    if self
                        .credential_by_id(id)?
                        .is_some_and(|credential| credential.revoked)
                    {
                        revoked.push(id);
                    }
                }
                tracing::info!(
                    event = "revocation_check_served",
                    ?node,
                    requested = credentials.len(),
                    revoked = revoked.len()
                );
                Ok(RevocationResult::Checked { revoked })
            }
        }
    }
}
