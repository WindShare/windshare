use super::{Key, PendingUsage, Reporter};
use anyhow::{Result, ensure};
use std::collections::BTreeMap;
use tokio::sync::watch;
use windshare_relay_access::usage::{
    Batch, Load, ReportBody, ReportResult, STATUS_BATCH_ENTRIES, USAGE_BATCH_ENTRIES, UsageRecord,
};

const _: () = assert!(crate::config::MAX_RESIDENT_SHARES <= STATUS_BATCH_ENTRIES);

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub(super) enum FlushMode {
    Due,
    All,
}

impl Reporter {
    fn status_batch(&self, resident_accounts: Vec<[u8; 16]>, created_at: u64) -> Result<Batch> {
        let load = self.node.snapshot();
        let issuer = self.authority.issuer()?;
        let (applied_policy_version, resident_shares) = self
            .node
            .access
            .reported_policy(issuer, self.store.resident_inventory());
        Ok(Batch {
            id: super::super::identity::random()?,
            issuer,
            node: self.signing_key.verifying_key().to_bytes(),
            created_at,
            body: ReportBody::Status {
                resident_accounts,
                load: Load {
                    applied_policy_version,
                    resident_shares,
                    relay_budget: self
                        .node
                        .state
                        .lock()
                        .map_err(|_| anyhow::anyhow!("node state"))?
                        .settings
                        .relay_budget,
                    active_sessions: load.active_sessions,
                    wire_bytes: load.wire_bytes,
                    forwarded_bytes: load.forwarded_bytes,
                    admission_refusals: load.admission_refusals,
                },
            },
        })
    }

    pub(super) async fn flush(
        &self,
        mode: FlushMode,
        reference_now: u64,
        clock: impl FnOnce() -> i64,
    ) -> Result<()> {
        let records = match mode {
            FlushMode::All => self.node.usage.drain_all(),
            FlushMode::Due => {
                let outcome = self.node.usage.drain_due(reference_now);
                if outcome.deferred_records > 0 {
                    tracing::debug!(
                        event = "usage_flush_coalesced",
                        flushed_records = outcome.ready.len(),
                        deferred_records = outcome.deferred_records,
                        deferred_bytes = outcome.deferred_bytes,
                    );
                }
                outcome.ready
            }
        };
        if records.is_empty() {
            return Ok(());
        }
        // The scheduling tick can precede a concurrent write across UTC midnight.
        let created_at = clock().unsigned_abs();
        let result = self.persist(&records, created_at).await;
        if result.is_err() {
            self.node.usage.restore(records);
        }
        result
    }

    async fn persist(&self, records: &BTreeMap<Key, PendingUsage>, created_at: u64) -> Result<()> {
        let issuer = self.authority.issuer()?;
        let node = self.signing_key.verifying_key().to_bytes();
        let records: Vec<_> = records
            .iter()
            .filter(|((i, _, _), _)| *i == issuer)
            .map(|((_, account, day), pending)| UsageRecord {
                account: *account,
                day: *day,
                bytes: pending.bytes,
            })
            .collect();
        if records.is_empty() {
            return Ok(());
        }
        let chunks: Vec<Vec<UsageRecord>> = records
            .chunks(USAGE_BATCH_ENTRIES)
            .map(ToOwned::to_owned)
            .collect();
        let store = self.store.clone();
        tokio::task::spawn_blocking(move || store.enqueue_usage(issuer, node, created_at, &chunks))
            .await??;
        Ok(())
    }

    pub(super) async fn needs_cursor_bootstrap(&self) -> Result<bool> {
        let issuer = self.authority.issuer()?;
        let store = self.store.clone();
        tokio::task::spawn_blocking(move || {
            Ok(!store.has_usage_cursor(issuer)? && store.has_pending_usage(issuer)?)
        })
        .await?
    }

    pub(super) async fn refresh(&self, versions: &watch::Sender<u64>) -> Result<()> {
        let issuer = self.authority.issuer()?;
        let accounts: Vec<_> = self
            .node
            .access
            .resident_accounts()
            .into_iter()
            .filter_map(|(i, a)| (i == issuer).then_some(a))
            .collect();
        let batch = self.status_batch(accounts.clone(), super::super::now().unsigned_abs())?;
        let (generation, reply, login) = self.report(&batch).await?;
        let ReportResult::Status {
            entitlements,
            restriction_version,
            policy,
            acknowledged_seq,
        } = reply.result
        else {
            anyhow::bail!("expected node status");
        };
        ensure!(
            policy.version > 0
                && entitlements.len() <= STATUS_BATCH_ENTRIES
                && entitlements.iter().all(|entry| {
                    entry.entitlement.valid_snapshot(reply.issued_at)
                        && accounts.binary_search(&entry.account).is_ok()
                }),
            "invalid node status"
        );
        let entitlement_count = entitlements.len();
        self.persist_status(generation, policy, entitlements, acknowledged_seq)
            .await?;
        versions.send_if_modified(|current| {
            if restriction_version <= *current {
                return false;
            }
            *current = restriction_version;
            true
        });
        self.node.access.observe_device_login(issuer, login);
        tracing::debug!(
            event = "authority_status_refreshed",
            node = ?batch.node,
            batch = ?batch.id,
            entitlements = entitlement_count,
            restriction_version,
            policy_version = policy.version,
            acknowledged_seq,
        );
        Ok(())
    }

    pub(super) async fn retry(&self) -> Result<()> {
        let store = self.store.clone();
        let issuer = self.authority.issuer()?;
        let node = self.signing_key.verifying_key().to_bytes();
        let pending =
            tokio::task::spawn_blocking(move || store.next_usage_batch(issuer, node)).await??;
        let Some(pending) = pending else {
            return Ok(());
        };
        let (generation, reply, _) = self.report(&pending.batch).await?;
        let ReportResult::UsageReceived { acknowledged_seq } = reply.result else {
            anyhow::bail!("expected usage receipt");
        };
        ensure!(
            acknowledged_seq == pending.seq.get(),
            "unexpected usage acknowledgement"
        );
        self.persist_generation(generation).await?;
        let store = self.store.clone();
        let slot = pending.slot;
        tokio::task::spawn_blocking(move || {
            store.acknowledge_usage(issuer, slot, acknowledged_seq)
        })
        .await??;
        let record_count = match &pending.batch.body {
            ReportBody::Usage { records, .. } => records.len(),
            ReportBody::Status { .. } => 0,
        };
        tracing::info!(
            event = "usage_batch_acknowledged",
            batch = ?pending.batch.id,
            node = ?pending.batch.node,
            seq = pending.seq.get(),
            records = record_count,
        );
        Ok(())
    }
}
