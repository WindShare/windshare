use super::{Database, Result, anyhow, params};
use crate::environment::Environment;
use std::time::Duration;
use tokio::sync::watch;
use windshare_relay_core::clock::UnixMillis;

// Bound each turn on the same SQLite writer used by registration and STOP.
const BATCH_SIZE: usize = 256;
const SWEEP_INTERVAL: Duration = Duration::from_mins(1);

pub(super) fn timestamp(at: UnixMillis) -> i64 {
    i64::try_from(at.0).unwrap_or(i64::MAX)
}

impl Database {
    pub(super) fn expire_stopped(&self, now: UnixMillis) -> Result<usize> {
        let connection = self
            .0
            .connection
            .lock()
            .map_err(|_| anyhow!("database lock poisoned"))?;
        // Selection and deletion share one statement. A subsequent registration
        // cannot inherit an earlier candidate's deletion, even on rowid reuse.
        let removed = connection.execute(
            "DELETE FROM shares WHERE rowid IN (
                SELECT rowid FROM shares WHERE stopped_expires_at <= ?1
                ORDER BY stopped_expires_at LIMIT ?2
            )",
            params![timestamp(now), i64::try_from(BATCH_SIZE)?],
        )?;
        drop(connection);
        Ok(removed)
    }

    pub(crate) async fn maintain_stops(
        &self,
        clock: &impl Environment,
        mut stopping: watch::Receiver<bool>,
    ) {
        while !*stopping.borrow() {
            let store = self.clone();
            let now = clock.now();
            let result = tokio::task::spawn_blocking(move || store.expire_stopped(now)).await;
            match result.unwrap_or_else(|error| Err(error.into())) {
                Ok(removed) => {
                    if removed > 0 {
                        tracing::debug!(event = "stopped_shares_expired", generation = %self.generation(), cutoff = now.0, removed);
                    }
                    if removed == BATCH_SIZE {
                        tokio::task::yield_now().await;
                        continue;
                    }
                }
                Err(error) => {
                    tracing::warn!(event = "stopped_share_expiry_failed", generation = %self.generation(), cutoff = now.0, %error);
                }
            }
            tokio::select! {
                _ = stopping.changed() => return,
                () = tokio::time::sleep(SWEEP_INTERVAL) => {}
            }
        }
    }
}
