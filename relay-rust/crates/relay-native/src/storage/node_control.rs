use super::{
    Database,
    access_control::{save_authority, save_update},
    budget::BudgetRecords,
};
use crate::node::{
    access::{AccessSnapshot, AccessUpdate, AuthorityState},
    contribution::Policy as ContributionPolicy,
};
use anyhow::{Result, anyhow, ensure};
use rusqlite::{Connection, OptionalExtension, params};
use std::num::NonZeroU64;
use windshare_relay_access::{
    Issuer,
    trust::Generation,
    usage::{
        AccountEntitlement, Batch, MAX_REPORT_RECORDS, MAX_USAGE_SEQ, ReportBody, UsageRecord,
    },
};

const NEXT_USAGE_BATCH_SQL: &str = "SELECT slot,node,created_at,records,seq,batch_id FROM usage_outbox WHERE issuer=?1 ORDER BY slot LIMIT 1";
pub const OVERSIZED_USAGE_BATCH_REASON: &str = "oversized_usage_batch";
pub const USAGE_SEQUENCE_CONFLICT_REASON: &str = "usage_sequence_conflict";

// A long outage must not turn a diagnostic snapshot into an unbounded
// scan under the SQLite lock shared with relay control.
const BACKLOG_SAMPLE_LIMIT: u32 = 64;

#[derive(Debug, Eq, PartialEq)]
pub struct UsageBacklog {
    pub head_slot: i64,
    pub head_created_at: u64,
    pub batches: u32,
    pub record_bytes: u64,
    pub truncated: bool,
}

impl UsageBacklog {
    fn read(connection: &Connection, issuer: Issuer) -> Result<Option<Self>> {
        // SQLite knows BLOB lengths without reading the payload. Slot order
        // identifies the next delivery even after a backward clock adjustment.
        let mut statement = connection.prepare(
            "SELECT slot, created_at, length(records) FROM usage_outbox
             WHERE issuer=?1 ORDER BY slot LIMIT ?2",
        )?;
        let mut rows = statement.query(params![issuer, BACKLOG_SAMPLE_LIMIT + 1])?;
        let Some(head) = rows.next()? else {
            return Ok(None);
        };
        let mut backlog = Self {
            head_slot: head.get(0)?,
            head_created_at: u64::try_from(head.get::<_, i64>(1)?)?,
            batches: 1,
            record_bytes: u64::from(head.get::<_, u32>(2)?),
            truncated: false,
        };
        while let Some(row) = rows.next()? {
            if backlog.batches == BACKLOG_SAMPLE_LIMIT {
                backlog.truncated = true;
                break;
            }
            backlog.batches += 1;
            backlog.record_bytes += u64::from(row.get::<_, u32>(2)?);
        }
        Ok(Some(backlog))
    }
}

#[derive(Clone, Debug, Eq, PartialEq)]
pub struct PendingUsageBatch {
    pub slot: i64,
    pub seq: NonZeroU64,
    pub batch: Batch,
}

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub struct UsageConflictOutcome {
    pub quarantined: bool,
    pub has_more: bool,
}

#[derive(Clone, Debug, Eq, PartialEq)]
pub enum NextUsageBatch {
    Ready(Box<PendingUsageBatch>),
    WaitingForCursor,
    Empty,
}

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum UsageCursorUpdate {
    Initialized,
    Unchanged,
    Advanced,
}

type OutboxRow = (i64, Vec<u8>, i64, Vec<u8>, Option<i64>, Option<Vec<u8>>);

struct UnstampedRow {
    slot: i64,
    created_at: u64,
    records: Vec<UsageRecord>,
}

enum DecodedRow {
    Ready(PendingUsageBatch),
    Unstamped(UnstampedRow),
    Quarantine {
        slot: i64,
        reason: &'static str,
        batch_node: Option<[u8; 32]>,
    },
}

impl Database {
    pub(crate) fn initialize_control(&self, now: u64) -> Result<AccessSnapshot> {
        let mut connection = self
            .0
            .connection
            .lock()
            .map_err(|_| anyhow!("database lock"))?;
        let transaction = connection.transaction()?;
        // Keep queue pops O(log N) under the shared SQLite mutex even during authority outages,
        // ordered by monotonic insertion slot so backward NTP steps cannot reorder usage batches.
        transaction.execute_batch(
            "CREATE TABLE IF NOT EXISTS usage_cursor(
              issuer BLOB PRIMARY KEY, acknowledged_seq INTEGER NOT NULL) STRICT, WITHOUT ROWID;
             CREATE TABLE IF NOT EXISTS usage_outbox(
              slot INTEGER PRIMARY KEY AUTOINCREMENT, issuer BLOB NOT NULL, node BLOB NOT NULL,
              created_at INTEGER NOT NULL, records BLOB NOT NULL, seq INTEGER, batch_id BLOB) STRICT;
             CREATE INDEX IF NOT EXISTS usage_outbox_queue
              ON usage_outbox(issuer, slot);
             CREATE TABLE IF NOT EXISTS usage_outbox_quarantine(
              slot INTEGER PRIMARY KEY, issuer BLOB NOT NULL, node BLOB NOT NULL,
              created_at INTEGER NOT NULL, records BLOB NOT NULL, seq INTEGER, batch_id BLOB,
              reason TEXT NOT NULL) STRICT;",
        )?;
        let snapshot = super::access_control::restore(&transaction, now)?;
        transaction.commit()?;
        drop(connection);
        Ok(snapshot)
    }

    pub(crate) fn persist_node_settings<T>(
        &self,
        budgets: BudgetRecords,
        generations: &[Generation],
        contribution: Option<ContributionPolicy>,
        prepare_access: impl FnOnce(Vec<AuthorityState>) -> Result<T>,
    ) -> Result<T> {
        if budgets.is_empty() && generations.is_empty() && contribution.is_none() {
            return prepare_access(Vec::new());
        }
        self.budget_transaction(budgets, |transaction| {
            if let Some(policy) = contribution {
                super::contribution::write(transaction, policy)?;
            }
            let authorities = generations
                .iter()
                .map(|&generation| save_authority(transaction, generation.into()))
                .collect::<Result<_>>()?;
            // Rejecting the prepared trust cache must roll back billing periods and contribution.
            prepare_access(authorities)
        })
    }

    pub(crate) fn needs_usage_cursor_bootstrap(&self, issuer: Issuer) -> Result<bool> {
        let connection = self
            .0
            .connection
            .lock()
            .map_err(|_| anyhow!("database lock"))?;
        let needed = read_usage_cursor(&connection, issuer)?.is_none()
            && has_pending_usage(&connection, issuer)?;
        drop(connection);
        Ok(needed)
    }

    pub(crate) fn usage_backlog(&self, issuer: Issuer) -> Result<Option<UsageBacklog>> {
        let connection = self
            .0
            .connection
            .lock()
            .map_err(|_| anyhow!("database lock"))?;
        let backlog = UsageBacklog::read(&connection, issuer);
        drop(connection);
        backlog
    }

    #[cfg(test)]
    pub(crate) fn has_usage_cursor(&self, issuer: Issuer) -> Result<bool> {
        let connection = self
            .0
            .connection
            .lock()
            .map_err(|_| anyhow!("database lock"))?;
        let exists = read_usage_cursor(&connection, issuer)?.is_some();
        drop(connection);
        Ok(exists)
    }

    #[cfg(test)]
    pub(crate) fn has_pending_usage(&self, issuer: Issuer) -> Result<bool> {
        let connection = self
            .0
            .connection
            .lock()
            .map_err(|_| anyhow!("database lock"))?;
        let exists = has_pending_usage(&connection, issuer)?;
        drop(connection);
        Ok(exists)
    }

    #[cfg(test)]
    pub(crate) fn sync_usage_cursor(&self, issuer: Issuer, acknowledged_seq: u64) -> Result<()> {
        let connection = self
            .0
            .connection
            .lock()
            .map_err(|_| anyhow!("database lock"))?;
        write_usage_cursor(&connection, issuer, acknowledged_seq)?;
        Ok(())
    }

    pub(crate) fn enqueue_usage(
        &self,
        issuer: Issuer,
        node: [u8; 32],
        created_at: u64,
        batches: &[Vec<UsageRecord>],
    ) -> Result<i64> {
        ensure!(issuer != [0; 32] && node != [0; 32], "invalid usage batch");
        let created_at_sql = i64::try_from(created_at)?;
        let budget = super::usage_batch::Budget::new(issuer, node, created_at)?;
        let mut encoded = Vec::with_capacity(batches.len());
        for records in batches {
            ensure!(
                valid_usage_records(records, created_at),
                "invalid usage batch"
            );
            let json = serde_json::to_vec(records)?;
            ensure!(
                records.len() <= windshare_relay_access::usage::USAGE_BATCH_ENTRIES
                    && budget.fits(json.len()),
                "oversized usage batch"
            );
            encoded.push(json);
        }
        let mut connection = self
            .0
            .connection
            .lock()
            .map_err(|_| anyhow!("database lock"))?;
        let transaction = connection.transaction()?;
        let mut first_slot = None;
        for records in encoded {
            transaction.execute(
                "INSERT INTO usage_outbox (issuer,node,created_at,records,seq,batch_id)
                 VALUES(?1,?2,?3,?4,NULL,NULL)",
                params![issuer.as_slice(), node.as_slice(), created_at_sql, records,],
            )?;
            first_slot.get_or_insert_with(|| transaction.last_insert_rowid());
        }
        let first_slot = first_slot.ok_or_else(|| anyhow!("empty usage submission"))?;
        transaction.commit()?;
        drop(connection);
        Ok(first_slot)
    }

    /// Returns the head-of-line usage batch once the authority cursor is known, stamping its
    /// monotonic sequence and request ID durably before transmission so retries remain identical.
    pub(crate) fn next_usage_batch(
        &self,
        issuer: Issuer,
        node: [u8; 32],
    ) -> Result<NextUsageBatch> {
        self.next_usage_batch_with_id(issuer, node, random_batch_id)
    }

    fn next_usage_batch_with_id(
        &self,
        issuer: Issuer,
        node: [u8; 32],
        mut next_id: impl FnMut() -> Result<[u8; 16]>,
    ) -> Result<NextUsageBatch> {
        let mut connection = self
            .0
            .connection
            .lock()
            .map_err(|_| anyhow!("database lock"))?;
        let Some(acknowledged) = read_usage_cursor(&connection, issuer)? else {
            // Distinguish queued batches waiting on cursor bootstrap from an empty outbox
            // inside the same lock so callers never silence a pending wake.
            let state = if has_pending_usage(&connection, issuer)? {
                NextUsageBatch::WaitingForCursor
            } else {
                NextUsageBatch::Empty
            };
            drop(connection);
            return Ok(state);
        };
        loop {
            let entry: Option<OutboxRow> = connection
                .query_row(NEXT_USAGE_BATCH_SQL, [issuer.as_slice()], |row| {
                    Ok((
                        row.get(0)?,
                        row.get(1)?,
                        row.get(2)?,
                        row.get(3)?,
                        row.get(4)?,
                        row.get(5)?,
                    ))
                })
                .optional()?;
            let Some(row) = entry else {
                drop(connection);
                return Ok(NextUsageBatch::Empty);
            };
            match decode_outbox_row(row, issuer, node, acknowledged)? {
                DecodedRow::Ready(pending) => {
                    drop(connection);
                    return Ok(NextUsageBatch::Ready(Box::new(pending)));
                }
                DecodedRow::Unstamped(unstamped) => {
                    let pending = stamp_usage_batch(
                        &mut connection,
                        issuer,
                        node,
                        acknowledged,
                        unstamped,
                        &mut next_id,
                    )?;
                    drop(connection);
                    return Ok(NextUsageBatch::Ready(Box::new(pending)));
                }
                DecodedRow::Quarantine {
                    slot,
                    reason,
                    batch_node,
                } => {
                    if quarantine_usage(&mut connection, issuer, slot, reason)? {
                        tracing::error!(
                            event = "usage_batch_quarantined",
                            slot,
                            ?issuer,
                            ?batch_node,
                            active_node = ?node,
                            reason
                        );
                    }
                }
            }
        }
    }

    pub(crate) fn settle_usage(
        &self,
        generation: Generation,
        slot: i64,
        seq: u64,
        balances: Vec<AccountEntitlement>,
        now: u64,
    ) -> Result<(AccessUpdate, bool)> {
        let mut connection = self
            .0
            .connection
            .lock()
            .map_err(|_| anyhow!("database lock"))?;
        let transaction = connection.transaction()?;
        // Restart must restore the new balances whenever it can no longer
        // replay the signed request that earned them.
        let update = save_update(&transaction, generation.into(), balances, now)?;
        let has_more = acknowledge(&transaction, generation.issuer, slot, seq)?;
        transaction.commit()?;
        drop(connection);
        Ok((update, has_more))
    }

    pub(crate) fn acknowledge_usage(
        &self,
        issuer: Issuer,
        slot: i64,
        acknowledged_seq: u64,
    ) -> Result<bool> {
        let mut connection = self
            .0
            .connection
            .lock()
            .map_err(|_| anyhow!("database lock"))?;
        let transaction = connection.transaction()?;
        let has_more = acknowledge(&transaction, issuer, slot, acknowledged_seq)?;
        transaction.commit()?;
        drop(connection);
        Ok(has_more)
    }

    /// Atomically quarantines a stamped head-of-line batch after a verified
    /// authority `UsageConflict` reply and advances the local cursor so newer
    /// queued batches can stamp at `acknowledged_seq + 1`.
    pub(crate) fn quarantine_conflicting_usage(
        &self,
        issuer: Issuer,
        slot: i64,
        seq: NonZeroU64,
    ) -> Result<UsageConflictOutcome> {
        let seq_sql = i64::try_from(seq.get())?;
        let mut connection = self
            .0
            .connection
            .lock()
            .map_err(|_| anyhow!("database lock"))?;
        let transaction = connection.transaction()?;
        // Guard the move with `seq=?3` so a stale conflict receipt cannot
        // quarantine an unstamped or differently sequenced row.
        let moved = transaction.execute(
            "INSERT INTO usage_outbox_quarantine (slot,issuer,node,created_at,records,seq,batch_id,reason)
             SELECT slot,issuer,node,created_at,records,seq,batch_id,?4 FROM usage_outbox
             WHERE slot=?1 AND issuer=?2 AND seq=?3",
            params![
                slot,
                issuer.as_slice(),
                seq_sql,
                USAGE_SEQUENCE_CONFLICT_REASON,
            ],
        )?;
        if moved > 0 {
            transaction.execute(
                "DELETE FROM usage_outbox WHERE slot=?1 AND issuer=?2 AND seq=?3",
                params![slot, issuer.as_slice(), seq_sql],
            )?;
        }
        write_usage_cursor(&transaction, issuer, seq.get())?;
        let has_more = has_pending_usage(&transaction, issuer)?;
        transaction.commit()?;
        drop(connection);
        Ok(UsageConflictOutcome {
            quarantined: moved > 0,
            has_more,
        })
    }
}

fn acknowledge(db: &Connection, issuer: Issuer, slot: i64, acknowledged_seq: u64) -> Result<bool> {
    db.execute(
        "DELETE FROM usage_outbox WHERE slot=?1 AND issuer=?2",
        params![slot, issuer.as_slice()],
    )?;
    write_usage_cursor(db, issuer, acknowledged_seq)?;
    has_pending_usage(db, issuer)
}

pub(super) fn write_usage_cursor(
    db: &Connection,
    issuer: Issuer,
    acknowledged_seq: u64,
) -> Result<UsageCursorUpdate> {
    ensure!(
        acknowledged_seq <= MAX_USAGE_SEQ,
        "usage sequence out of range"
    );
    let previous = read_usage_cursor(db, issuer)?;
    // Avoid dirtying SQLite on routine heartbeats and let Status detect only real durable advances.
    if previous.is_some_and(|current| acknowledged_seq <= current) {
        return Ok(UsageCursorUpdate::Unchanged);
    }
    db.execute(
        "INSERT INTO usage_cursor (issuer, acknowledged_seq) VALUES(?1,?2)
         ON CONFLICT(issuer) DO UPDATE
          SET acknowledged_seq = MAX(usage_cursor.acknowledged_seq, excluded.acknowledged_seq)",
        params![issuer.as_slice(), i64::try_from(acknowledged_seq)?],
    )?;
    Ok(if previous.is_some() {
        UsageCursorUpdate::Advanced
    } else {
        UsageCursorUpdate::Initialized
    })
}

fn read_usage_cursor(db: &Connection, issuer: Issuer) -> Result<Option<u64>> {
    let raw: Option<i64> = db
        .query_row(
            "SELECT acknowledged_seq FROM usage_cursor WHERE issuer=?1",
            [issuer.as_slice()],
            |row| row.get(0),
        )
        .optional()?;
    raw.map(|value| {
        let seq = u64::try_from(value).map_err(|_| anyhow!("negative usage cursor"))?;
        ensure!(seq <= MAX_USAGE_SEQ, "usage cursor out of range");
        Ok(seq)
    })
    .transpose()
}

fn has_pending_usage(db: &Connection, issuer: Issuer) -> Result<bool> {
    Ok(db
        .query_row(
            "SELECT 1 FROM usage_outbox WHERE issuer=?1 LIMIT 1",
            [issuer.as_slice()],
            |_| Ok(()),
        )
        .optional()?
        .is_some())
}

fn stamp_usage_batch(
    connection: &mut Connection,
    issuer: Issuer,
    node: [u8; 32],
    acknowledged: u64,
    row: UnstampedRow,
    next_id: &mut impl FnMut() -> Result<[u8; 16]>,
) -> Result<PendingUsageBatch> {
    let seq_value = acknowledged
        .checked_add(1)
        .filter(|&value| value <= MAX_USAGE_SEQ)
        .ok_or_else(|| anyhow!("usage sequence exhausted"))?;
    let seq = NonZeroU64::new(seq_value).expect("incremented sequence is non-zero");
    let id = next_id()?;
    ensure!(id != [0; 16], "zero usage batch id");
    let transaction = connection.transaction()?;
    let updated = transaction.execute(
        "UPDATE usage_outbox SET seq=?1, batch_id=?2
         WHERE slot=?3 AND issuer=?4 AND seq IS NULL",
        params![
            i64::try_from(seq.get())?,
            id.as_slice(),
            row.slot,
            issuer.as_slice()
        ],
    )?;
    ensure!(updated == 1, "usage outbox row disappeared before stamping");
    transaction.commit()?;
    Ok(PendingUsageBatch {
        slot: row.slot,
        seq,
        batch: Batch {
            id,
            node,
            issuer,
            created_at: row.created_at,
            body: ReportBody::Usage {
                seq,
                records: row.records,
            },
        },
    })
}

fn decode_outbox_row(
    row: OutboxRow,
    issuer: Issuer,
    active_node: [u8; 32],
    acknowledged: u64,
) -> Result<DecodedRow> {
    let (slot, node_bytes, raw_created_at, raw_records, raw_seq, raw_batch_id) = row;
    let Ok(batch_node): std::result::Result<[u8; 32], _> = node_bytes.try_into() else {
        return Ok(DecodedRow::Quarantine {
            slot,
            reason: "metadata_mismatch",
            batch_node: None,
        });
    };
    if batch_node != active_node {
        return Ok(DecodedRow::Quarantine {
            slot,
            reason: "node_identity_mismatch",
            batch_node: Some(batch_node),
        });
    }
    let Ok(created_at) = u64::try_from(raw_created_at) else {
        return Ok(DecodedRow::Quarantine {
            slot,
            reason: "invalid_usage_batch",
            batch_node: Some(batch_node),
        });
    };
    let Ok(records) = serde_json::from_slice::<Vec<UsageRecord>>(&raw_records) else {
        return Ok(DecodedRow::Quarantine {
            slot,
            reason: "invalid_json",
            batch_node: Some(batch_node),
        });
    };
    if !valid_usage_records(&records, created_at) {
        return Ok(DecodedRow::Quarantine {
            slot,
            reason: "invalid_usage_batch",
            batch_node: Some(batch_node),
        });
    }
    match (raw_seq, raw_batch_id) {
        (None, None) => {
            let next_seq = NonZeroU64::new(acknowledged.saturating_add(1).min(MAX_USAGE_SEQ))
                .expect("positive sequence limit");
            if !super::usage_batch::Budget::fits_unstamped(
                issuer,
                batch_node,
                created_at,
                next_seq,
                raw_records.len(),
                &records,
            )? {
                return Ok(DecodedRow::Quarantine {
                    slot,
                    reason: OVERSIZED_USAGE_BATCH_REASON,
                    batch_node: Some(batch_node),
                });
            }
            Ok(DecodedRow::Unstamped(UnstampedRow {
                slot,
                created_at,
                records,
            }))
        }
        (Some(stored_seq), Some(id_bytes)) => {
            let Ok(parsed_seq) = u64::try_from(stored_seq) else {
                return Ok(DecodedRow::Quarantine {
                    slot,
                    reason: "metadata_mismatch",
                    batch_node: Some(batch_node),
                });
            };
            let Some(seq) = NonZeroU64::new(parsed_seq).filter(|s| s.get() <= MAX_USAGE_SEQ) else {
                return Ok(DecodedRow::Quarantine {
                    slot,
                    reason: "metadata_mismatch",
                    batch_node: Some(batch_node),
                });
            };
            let Ok(id): std::result::Result<[u8; 16], _> = id_bytes.try_into() else {
                return Ok(DecodedRow::Quarantine {
                    slot,
                    reason: "metadata_mismatch",
                    batch_node: Some(batch_node),
                });
            };
            if id == [0; 16] {
                return Ok(DecodedRow::Quarantine {
                    slot,
                    reason: "metadata_mismatch",
                    batch_node: Some(batch_node),
                });
            }
            if seq.get() < acknowledged {
                return Ok(DecodedRow::Quarantine {
                    slot,
                    reason: "usage_sequence_superseded",
                    batch_node: Some(batch_node),
                });
            }
            if seq.get() > acknowledged.saturating_add(1) {
                return Ok(DecodedRow::Quarantine {
                    slot,
                    reason: "usage_sequence_gap",
                    batch_node: Some(batch_node),
                });
            }
            let batch = Batch {
                id,
                node: batch_node,
                issuer,
                created_at,
                body: ReportBody::Usage { seq, records },
            };
            if !super::usage_batch::Budget::fits_stamped(&batch, raw_records.len())? {
                return Ok(DecodedRow::Quarantine {
                    slot,
                    reason: OVERSIZED_USAGE_BATCH_REASON,
                    batch_node: Some(batch_node),
                });
            }
            Ok(DecodedRow::Ready(PendingUsageBatch { slot, seq, batch }))
        }
        (Some(_), None) | (None, Some(_)) => Ok(DecodedRow::Quarantine {
            slot,
            reason: "metadata_mismatch",
            batch_node: Some(batch_node),
        }),
    }
}

fn quarantine_usage(
    connection: &mut Connection,
    issuer: Issuer,
    slot: i64,
    reason: &str,
) -> Result<bool> {
    let transaction = connection.transaction()?;
    // Keep the original bytes for accounting recovery, even if they cannot be decoded.
    let moved = transaction.execute(
        "INSERT INTO usage_outbox_quarantine (slot,issuer,node,created_at,records,seq,batch_id,reason)
         SELECT slot,issuer,node,created_at,records,seq,batch_id,?3 FROM usage_outbox
         WHERE slot=?1 AND issuer=?2",
        params![slot, issuer.as_slice(), reason],
    )?;
    if moved == 0 {
        return Ok(false);
    }
    transaction.execute(
        "DELETE FROM usage_outbox WHERE slot=?1 AND issuer=?2",
        params![slot, issuer.as_slice()],
    )?;
    transaction.commit()?;
    Ok(true)
}

fn random_batch_id() -> Result<[u8; 16]> {
    let mut bytes = [0; 16];
    getrandom::fill(&mut bytes).map_err(|error| anyhow!("usage batch entropy: {error}"))?;
    Ok(bytes)
}

fn valid_usage_records(records: &[UsageRecord], created_at: u64) -> bool {
    !records.is_empty()
        && records.len() <= MAX_REPORT_RECORDS
        && records.iter().all(|record| record.valid(created_at))
}

#[cfg(test)]
#[path = "node_control_tests.rs"]
mod tests;
