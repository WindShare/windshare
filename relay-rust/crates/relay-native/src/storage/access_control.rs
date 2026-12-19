mod quotas;

mod revocations;

use super::{Database, node_control::UsageCursorUpdate};
use crate::node::access::{AccessSnapshot, AccessUpdate, AuthorityState};
use anyhow::{Result, anyhow};
use rusqlite::{Connection, OptionalExtension, params};
use windshare_relay_access::{
    Issuer,
    blocks::Blocks,
    trust::Generation,
    usage::{AccountEntitlement, NodePolicy},
};

const SCHEMA: &str = "
    CREATE TABLE IF NOT EXISTS access_authorities(
        issuer BLOB PRIMARY KEY, body BLOB NOT NULL) STRICT, WITHOUT ROWID;
    CREATE TABLE IF NOT EXISTS access_blocks(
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

pub(super) fn save_update(
    db: &Connection,
    authority: AuthorityState,
    snapshots: Vec<AccountEntitlement>,
    now: u64,
) -> Result<AccessUpdate> {
    let authority = save_authority(db, authority)?;
    let quota_day_floor = quotas::day_floor(db)?;
    let quotas = quotas::save_batch(
        db,
        authority.generation.issuer,
        snapshots,
        quota_day_floor,
        now,
    )?;
    Ok(AccessUpdate {
        authority,
        quotas,
        quota_day_floor,
    })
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
        let update = save_update(
            &transaction,
            AuthorityState { generation, policy },
            snapshots,
            now,
        )?;
        transaction.commit()?;
        drop(connection);
        Ok(SavedAccessReport {
            update,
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

    pub(crate) fn save_blocks(&self, issuer: Issuer, blocks: &Blocks) -> Result<()> {
        let connection = self
            .0
            .connection
            .lock()
            .map_err(|_| anyhow!("database lock"))?;
        write_blocks(&connection, issuer, blocks)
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
    let mut statement = db.prepare("SELECT issuer,body FROM access_blocks")?;
    let blocks = statement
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
        blocks,
        revocations: revocations::restore(db)?,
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

fn write_blocks(db: &Connection, issuer: Issuer, blocks: &Blocks) -> Result<()> {
    // Big-endian bytes preserve the unsigned protocol version's order in SQLite.
    db.execute(
        "INSERT INTO access_blocks VALUES(?1,?2,?3)
         ON CONFLICT(issuer) DO UPDATE SET version=excluded.version,body=excluded.body
         WHERE excluded.version > access_blocks.version",
        params![
            issuer,
            blocks.version.to_be_bytes(),
            serde_json::to_vec(blocks)?
        ],
    )?;
    Ok(())
}

#[cfg(test)]
#[path = "access_control_tests.rs"]
mod tests;
