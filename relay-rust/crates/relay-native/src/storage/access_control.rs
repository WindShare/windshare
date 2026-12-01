mod quotas;

pub(super) fn migrate_v6(db: &Connection) -> Result<usize> {
    if !db.table_exists(None, "access_quotas")? {
        return Ok(0);
    }
    db.execute_batch(
        "ALTER TABLE access_quotas RENAME TO access_quotas_v6;
        DROP INDEX IF EXISTS access_quota_days; DROP INDEX IF EXISTS access_quota_expiries;",
    )?;
    db.execute_batch(quotas::SCHEMA)?;
    let migrated_quotas = db.execute(
        "INSERT INTO access_quotas(issuer,account,day,version,valid_until)
        SELECT issuer,account,day,version,valid_until FROM access_quotas_v6",
        [],
    )?;
    db.execute_batch("DROP TABLE access_quotas_v6;")?;
    Ok(migrated_quotas)
}

use super::{Database, node_control::UsageCursorUpdate};
use crate::node::access::{AccessSnapshot, AccessUpdate, AuthorityState};
use anyhow::{Result, anyhow};
use rusqlite::{Connection, OptionalExtension, params};
use windshare_relay_access::{
    Issuer,
    restrictions::Restrictions,
    trust::Generation,
    usage::{AccountEntitlement, NodePolicy},
};

const SCHEMA: &str = "
    CREATE TABLE IF NOT EXISTS access_authorities(
        issuer BLOB PRIMARY KEY, body BLOB NOT NULL) STRICT, WITHOUT ROWID;
    CREATE TABLE IF NOT EXISTS access_restrictions(
        issuer BLOB PRIMARY KEY, version BLOB NOT NULL, body BLOB NOT NULL) STRICT;";

#[derive(Clone, Copy)]
pub enum AccessReport {
    Entitlements,
    Status {
        policy: NodePolicy,
        acknowledged_seq: u64,
    },
}

pub struct SavedAccessReport {
    pub update: AccessUpdate,
    pub usage_cursor: Option<UsageCursorUpdate>,
}

impl Database {
    pub(crate) fn save_authority(&self, generation: Generation) -> Result<AuthorityState> {
        let connection = self
            .0
            .connection
            .lock()
            .map_err(|_| anyhow!("database lock"))?;
        save_authority(&connection, generation.into())
    }

    pub(crate) fn save_access_report(
        &self,
        generation: Generation,
        report: AccessReport,
        snapshots: Vec<AccountEntitlement>,
        now: u64,
    ) -> Result<SavedAccessReport> {
        let mut connection = self
            .0
            .connection
            .lock()
            .map_err(|_| anyhow!("database lock"))?;
        let transaction = connection.transaction()?;
        let (policy, usage_cursor) = match report {
            AccessReport::Entitlements => (None, None),
            AccessReport::Status {
                policy,
                acknowledged_seq,
            } => (
                Some(policy),
                Some(super::node_control::write_usage_cursor(
                    &transaction,
                    generation.issuer,
                    acknowledged_seq,
                )?),
            ),
        };
        let authority = save_authority(&transaction, AuthorityState { generation, policy })?;
        let quota_day_floor = quotas::day_floor(&transaction)?;
        let quotas = quotas::save_batch(
            &transaction,
            authority.generation.issuer,
            snapshots,
            quota_day_floor,
            now,
        )?;
        transaction.commit()?;
        drop(connection);
        Ok(SavedAccessReport {
            update: AccessUpdate {
                authority,
                quotas,
                quota_day_floor,
            },
            usage_cursor,
        })
    }

    pub(crate) fn prune_quotas(&self, now: u64) -> Result<u64> {
        let mut connection = self
            .0
            .connection
            .lock()
            .map_err(|_| anyhow!("database lock"))?;
        let transaction = connection.transaction()?;
        let day = quotas::prune(&transaction, now)?;
        transaction.commit()?;
        drop(connection);
        Ok(day)
    }

    pub(crate) fn save_restrictions(
        &self,
        issuer: Issuer,
        restrictions: &Restrictions,
    ) -> Result<()> {
        let connection = self
            .0
            .connection
            .lock()
            .map_err(|_| anyhow!("database lock"))?;
        write_restrictions(&connection, issuer, restrictions)
    }
}

pub(super) fn restore(db: &Connection, now: u64) -> Result<AccessSnapshot> {
    db.execute_batch(SCHEMA)?;
    db.execute_batch(quotas::SCHEMA)?;
    // Establish the durable UTC day floor even on nodes that start without a reporter.
    let quota_day_floor = quotas::prune(db, now)?;
    let mut statement = db.prepare("SELECT body FROM access_authorities")?;
    let authorities = statement
        .query_map([], |row| row.get::<_, Vec<u8>>(0))?
        .map(|row| Ok(serde_json::from_slice(&row?)?))
        .collect::<Result<_>>()?;
    let mut statement = db.prepare("SELECT issuer,body FROM access_restrictions")?;
    let restrictions = statement
        .query_map([], |row| {
            Ok((row.get::<_, Issuer>(0)?, row.get::<_, Vec<u8>>(1)?))
        })?
        .map(|row| {
            let (issuer, body) = row?;
            Ok((issuer, serde_json::from_slice(&body)?))
        })
        .collect::<Result<_>>()?;
    Ok(AccessSnapshot {
        authorities,
        restrictions,
        quotas: quotas::restore(db)?,
        quota_day_floor,
    })
}

pub(super) fn save_authority(db: &Connection, next: AuthorityState) -> Result<AuthorityState> {
    let issuer = next.generation.issuer;
    let body: Option<Vec<u8>> = db
        .query_row(
            "SELECT body FROM access_authorities WHERE issuer=?1",
            [issuer],
            |row| row.get(0),
        )
        .optional()?;
    let mut current = next;
    if let Some(body) = body {
        let previous: AuthorityState = serde_json::from_slice(&body)?;
        current = previous;
        current.merge(next)?;
        if current == previous {
            return Ok(current);
        }
    }
    db.execute(
        "INSERT INTO access_authorities VALUES(?1,?2)
         ON CONFLICT(issuer) DO UPDATE SET body=excluded.body",
        params![issuer, serde_json::to_vec(&current)?],
    )?;
    Ok(current)
}

fn write_restrictions(db: &Connection, issuer: Issuer, restrictions: &Restrictions) -> Result<()> {
    // Big-endian bytes preserve the unsigned protocol version's order in SQLite.
    db.execute(
        "INSERT INTO access_restrictions VALUES(?1,?2,?3)
         ON CONFLICT(issuer) DO UPDATE SET version=excluded.version,body=excluded.body
         WHERE excluded.version > access_restrictions.version",
        params![
            issuer,
            restrictions.version.to_be_bytes(),
            serde_json::to_vec(restrictions)?
        ],
    )?;
    Ok(())
}

#[cfg(test)]
#[path = "access_control_tests.rs"]
mod tests;
