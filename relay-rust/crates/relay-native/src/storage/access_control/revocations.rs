use super::Database;
use crate::node::access::RevocationState;
use anyhow::{Result, anyhow, ensure};
use rusqlite::{Connection, params};
use std::collections::BTreeMap;
use windshare_relay_access::{CredentialId, Issuer};

const SCHEMA: &str = "
    CREATE TABLE IF NOT EXISTS access_revocation_cursors(
        issuer BLOB PRIMARY KEY, seq BLOB NOT NULL CHECK(length(seq)=8)) STRICT, WITHOUT ROWID;
    CREATE TABLE IF NOT EXISTS access_revocations(
        issuer BLOB NOT NULL, credential BLOB NOT NULL,
        expires_at BLOB NOT NULL CHECK(length(expires_at)=8),
        PRIMARY KEY(issuer, credential)) STRICT, WITHOUT ROWID;";

pub(super) fn restore(db: &Connection) -> Result<BTreeMap<Issuer, RevocationState>> {
    db.execute_batch(SCHEMA)?;
    let mut cursors = db.prepare("SELECT issuer,seq FROM access_revocation_cursors")?;
    let mut logs = cursors
        .query_map([], |row| {
            Ok((
                row.get::<_, Issuer>(0)?,
                RevocationState {
                    seq: u64::from_be_bytes(row.get(1)?),
                    credentials: BTreeMap::new(),
                },
            ))
        })?
        .collect::<rusqlite::Result<BTreeMap<_, _>>>()?;
    // Restore even expired entries. A crash may have interrupted the transition to Grace.
    let mut statement =
        db.prepare("SELECT issuer,credential,expires_at FROM access_revocations")?;
    let mut rows = statement.query([])?;
    while let Some(row) = rows.next()? {
        let issuer: Issuer = row.get(0)?;
        let log = logs
            .get_mut(&issuer)
            .ok_or_else(|| anyhow!("missing revocation cursor"))?;
        log.credentials
            .insert(row.get(1)?, u64::from_be_bytes(row.get(2)?));
    }
    Ok(logs)
}

impl Database {
    pub(crate) fn save_revocations(&self, issuer: Issuer, page: &RevocationState) -> Result<()> {
        let mut db = self
            .0
            .connection
            .lock()
            .map_err(|_| anyhow!("database lock"))?;
        let tx = db.transaction()?;
        let advanced = tx.execute(
            "INSERT INTO access_revocation_cursors VALUES(?1,?2)
             ON CONFLICT(issuer) DO UPDATE SET seq=excluded.seq WHERE excluded.seq > seq",
            params![issuer, page.seq.to_be_bytes()],
        )?;
        ensure!(advanced == 1, "stale revocation page");
        {
            let mut upsert = tx.prepare(
                "INSERT INTO access_revocations VALUES(?1,?2,?3)
                 ON CONFLICT(issuer,credential) DO UPDATE SET expires_at=MAX(expires_at,excluded.expires_at)"
            )?;
            for (&id, &expiry) in &page.credentials {
                upsert.execute(params![issuer, id, expiry.to_be_bytes()])?;
            }
        }
        tx.commit()?;
        drop(db);
        Ok(())
    }

    pub(crate) fn delete_revocations(
        &self,
        expired: &[(Issuer, CredentialId)],
        now: u64,
    ) -> Result<()> {
        let mut db = self
            .0
            .connection
            .lock()
            .map_err(|_| anyhow!("database lock"))?;
        let tx = db.transaction()?;
        {
            let mut delete = tx.prepare(
                "DELETE FROM access_revocations WHERE issuer=?1 AND credential=?2 AND expires_at <= ?3"
            )?;
            for &(issuer, id) in expired {
                delete.execute(params![issuer, id, now.to_be_bytes()])?;
            }
        }
        tx.commit()?;
        drop(db);
        Ok(())
    }
}
