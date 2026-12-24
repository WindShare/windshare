use super::{BUSY_TIMEOUT, SCHEMA_VERSION, recovery_filter};
use anyhow::{Context, Result, bail, ensure};
use rusqlite::{Connection, OpenFlags, TransactionBehavior, params};
use std::{
    fs,
    num::NonZeroU64,
    path::{Path, PathBuf},
};
use windshare_relay_core::identifiers::RelayIdentity;

enum Layout {
    Fresh,
    Current { generation: i64 },
}

pub fn check_upgrade(path: &Path, relay: Option<RelayIdentity>) -> Result<()> {
    let layout = read_snapshot(path, relay)
        .with_context(|| format!("checking relay database {}", path.display()))?;
    let (status, current) = match layout {
        Layout::Fresh => ("fresh", None),
        Layout::Current { .. } => ("compatible", Some(SCHEMA_VERSION)),
    };
    tracing::info!(
        event = "relay_storage_preflight",
        status,
        current,
        target = SCHEMA_VERSION,
    );
    Ok(())
}

pub(super) fn existing_path(path: &Path) -> Result<Option<PathBuf>> {
    ensure!(
        !path.as_os_str().is_empty() && path != Path::new(":memory:"),
        "native authority requires a durable database"
    );
    match fs::symlink_metadata(path) {
        Err(error) if error.kind() == std::io::ErrorKind::NotFound => {
            let parent = path
                .parent()
                .filter(|p| !p.as_os_str().is_empty())
                .unwrap_or_else(|| Path::new("."));
            ensure!(fs::metadata(parent)?.is_dir(), "invalid database directory");
            // A partial backup can leave committed data beside a missing main file.
            // Creating an empty database here would hide a recovery problem.
            ensure!(
                !has_sidecars(path)?,
                "relay database missing with remaining SQLite sidecars"
            );
            return Ok(None);
        }
        Err(error) => return Err(error.into()),
        Ok(_) => {}
    }
    let path = path.canonicalize()?;
    ensure!(path.is_file(), "expected a regular database file");
    Ok(Some(path))
}

fn has_sidecars(path: &Path) -> Result<bool> {
    for suffix in ["-wal", "-shm", "-journal"] {
        let mut sibling = path.as_os_str().to_owned();
        sibling.push(suffix);
        if Path::new(&sibling).try_exists()? {
            return Ok(true);
        }
    }
    Ok(false)
}

fn read_snapshot(path: &Path, relay: Option<RelayIdentity>) -> Result<Layout> {
    let Some(path) = existing_path(path)? else {
        return Ok(Layout::Fresh);
    };
    let modified = fs::metadata(&path)?.modified()?;
    if has_sidecars(&path)? {
        // The entire schema may still be in the WAL. Use SQLite's snapshot
        // isolation so a running host can continue committing transactions.
        let mut db = Connection::open_with_flags(path, OpenFlags::SQLITE_OPEN_READ_ONLY)?;
        db.busy_timeout(BUSY_TIMEOUT)?;
        let snapshot = db.transaction_with_behavior(TransactionBehavior::Deferred)?;
        return inspect(&snapshot, relay);
    }

    // Even a read-only SQLite connection can create WAL and SHM files on a
    // checkpointed database. Discard this result if a writer appeared meanwhile.
    let mut uri =
        url::Url::from_file_path(&path).map_err(|()| anyhow::anyhow!("invalid database path"))?;
    uri.set_query(Some("immutable=1"));
    let db = Connection::open_with_flags(
        uri.as_str(),
        OpenFlags::SQLITE_OPEN_READ_ONLY | OpenFlags::SQLITE_OPEN_URI,
    )?;
    let layout = inspect(&db, relay)?;
    ensure!(
        !has_sidecars(&path)? && fs::metadata(&path)?.modified()? == modified,
        "relay database changed during preflight, retry the check"
    );
    Ok(layout)
}

fn inspect(db: &Connection, relay: Option<RelayIdentity>) -> Result<Layout> {
    // Host identity and schema are installed atomically. A populated database
    // without its singleton must never be adopted as an empty relay.
    let empty: bool = db.query_row(
        "SELECT NOT EXISTS(SELECT 1 FROM sqlite_schema)",
        [],
        |row| row.get(0),
    )?;
    if empty {
        return Ok(Layout::Fresh);
    }
    let (format, stored_relay, generation): (i64, Vec<u8>, i64) = db
        .query_row(
            "SELECT format, relay, generation FROM host WHERE singleton = 1",
            [],
            |row| Ok((row.get(0)?, row.get(1)?, row.get(2)?)),
        )
        .context("missing or invalid relay host identity")?;
    if format != SCHEMA_VERSION {
        let (action, guidance) = if format < SCHEMA_VERSION {
            (
                "rebuild_required",
                "back up the relay database before rebuilding it",
            )
        } else {
            (
                "newer_schema",
                "use a relay build supporting the newer database",
            )
        };
        tracing::error!(
            event = "relay_schema_incompatible",
            current = format,
            target = SCHEMA_VERSION,
            action,
        );
        bail!(
            "unsupported native authority schema (current={format}, target={SCHEMA_VERSION}), {guidance}"
        );
    }
    let relay =
        relay.context("an existing database requires an explicit endpoint or fixed listen port")?;
    ensure!(
        stored_relay == relay.as_bytes(),
        "database belongs to a different public endpoint"
    );
    ensure!(generation > 0, "invalid generation");
    ensure!(generation < i64::MAX, "connection generation exhausted");
    // Preparing verifies the columns required for recovery without reading share records.
    db.prepare("SELECT share, record, descriptor, stopped_expires_at FROM shares")?;
    Ok(Layout::Current { generation })
}

pub(super) fn initialize(connection: &mut Connection, relay: RelayIdentity) -> Result<NonZeroU64> {
    let transaction = connection.transaction_with_behavior(TransactionBehavior::Immediate)?;
    // Recheck under the writer transaction even if an installer inspected an earlier snapshot.
    let generation = match inspect(&transaction, Some(relay))? {
        Layout::Fresh => 1,
        Layout::Current { generation } => generation + 1,
    };
    transaction.execute_batch(
        "CREATE TABLE IF NOT EXISTS host (
            singleton INTEGER PRIMARY KEY CHECK(singleton = 1),
            format INTEGER NOT NULL,
            relay BLOB NOT NULL CHECK(length(relay) = 32),
            generation INTEGER NOT NULL CHECK(generation > 0)
         ) STRICT;
         CREATE TABLE IF NOT EXISTS discovery_cache(singleton INTEGER PRIMARY KEY CHECK(singleton=1),records BLOB NOT NULL) STRICT;
         CREATE TABLE IF NOT EXISTS contribution(singleton INTEGER PRIMARY KEY CHECK(singleton=1),policy TEXT NOT NULL) STRICT;
         CREATE TABLE IF NOT EXISTS shares (
            share BLOB PRIMARY KEY CHECK(length(share) = 12),
            record BLOB NOT NULL,
            descriptor BLOB,
            stopped_expires_at INTEGER CHECK(stopped_expires_at IS NULL OR descriptor IS NULL)
         ) STRICT;",
    )?;
    transaction.execute_batch(&format!(
        "CREATE INDEX IF NOT EXISTS shares_needing_recovery ON shares(share) WHERE {}",
        recovery_filter()
    ))?;
    transaction.execute_batch(
        "CREATE INDEX IF NOT EXISTS shares_stop_expiry ON shares(stopped_expires_at)
         WHERE stopped_expires_at IS NOT NULL",
    )?;
    transaction.execute(
        "INSERT INTO host VALUES (1, ?1, ?2, ?3)
         ON CONFLICT(singleton) DO UPDATE SET format=excluded.format,generation=excluded.generation",
        params![SCHEMA_VERSION, relay.as_bytes(), generation],
    )?;
    transaction.commit()?;
    NonZeroU64::new(u64::try_from(generation)?).context("invalid generation")
}
