use super::{Key, PendingUsage, Reporter, backoff::AuthorityError};
use crate::storage::node_control::{NextUsageBatch, USAGE_SEQUENCE_CONFLICT_REASON};
use anyhow::Result;
use std::{collections::BTreeMap, sync::atomic::Ordering};
use windshare_relay_access::trust::Generation;
use windshare_relay_access::usage::{
    AccountEntitlement, Batch, Load, ReportBody, ReportResult, STATUS_BATCH_ENTRIES,
    SettlementBalance, SyncWatermarks, UsageRecord, priority_accounts,
};

const _: () = assert!(crate::config::MAX_RESIDENT_SHARES <= STATUS_BATCH_ENTRIES);

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub(super) enum FlushMode {
    Due,
    All,
}

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub(super) struct StatusRefresh {
    pub disabled: bool,
    pub sync: Option<SyncWatermarks>,
    pub cursor_advanced: bool,
}

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub(super) enum BatchDelivery {
    Idle,
    WaitingForCursor,
    Acknowledged { has_more: bool },
    QuarantinedConflict { has_more: bool },
}

impl Reporter {
    fn status_batch(
        &self,
        issuer: windshare_relay_access::Issuer,
        created_at: u64,
    ) -> Result<Batch> {
        let load = self.node.snapshot();
        let status = self
            .node
            .access
            .reported_status(issuer, self.store.resident_inventory());
        Ok(Batch {
            id: super::super::identity::random()?,
            issuer,
            node: self.signing_key.verifying_key().to_bytes(),
            created_at,
            body: ReportBody::Status {
                resident_accounts: status.resident_accounts,
                build: self.build.clone(),
                load: Load {
                    applied_policy_version: status.applied_policy_version,
                    resident_shares: status.resident_shares,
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
                    connections: load.connections.map(Box::new),
                },
            },
        })
    }

    pub(super) async fn flush(
        &self,
        mode: FlushMode,
        reference_now: u64,
        clock: impl FnOnce() -> i64,
    ) -> Result<bool> {
        let checkpointed_epoch = self.node.governor.checkpoint_priority();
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
            self.flushed_epoch
                .fetch_max(checkpointed_epoch, Ordering::Release);
            return Ok(false);
        }
        // The scheduling tick can precede a concurrent write across UTC midnight.
        let created_at = records.iter().fold(
            clock().max(0).cast_unsigned(),
            |latest, ((_, _, day), usage)| {
                let end = usage
                    .priority_intervals
                    .last()
                    .and_then(|interval| interval.absolute_end_seconds(*day))
                    .unwrap_or_else(|| day.saturating_mul(super::DAY_SECONDS));
                latest.max(end)
            },
        );
        let result = self.persist(&records, created_at).await;
        if result.is_err() {
            self.node.usage.restore(records);
        } else {
            self.flushed_epoch
                .fetch_max(checkpointed_epoch, Ordering::Release);
        }
        result
    }

    async fn persist(
        &self,
        records: &BTreeMap<Key, PendingUsage>,
        created_at: u64,
    ) -> Result<bool> {
        let issuer = self.authority.issuer()?;
        let node = self.signing_key.verifying_key().to_bytes();
        let records: Vec<_> = records
            .iter()
            .filter(|((i, _, _), _)| *i == issuer)
            .map(|((_, account, day), pending)| UsageRecord {
                account: *account,
                day: *day,
                bytes: pending.bytes,
                priority_intervals: pending.priority_intervals.clone(),
            })
            .collect();
        if records.is_empty() {
            return Ok(false);
        }
        let store = self.store.clone();
        tokio::task::spawn_blocking(move || {
            let chunks = crate::storage::usage_batch::Budget::new(issuer, node, created_at)?.split(records)?;
            store.enqueue_usage(issuer, node, created_at, &chunks)?;
            for record in chunks.iter().flatten().filter(|r| !r.priority_intervals.is_empty()) {
                tracing::debug!(event = "priority_intervals_flushed", ?node, account = ?record.account,
                    day = record.day, intervals = record.priority_intervals.len(),
                    duration_ms = record.priority_intervals.iter().map(|i| i.duration_ms()).sum::<u64>());
            }
            Ok::<_, anyhow::Error>(())
        }).await??;
        Ok(true)
    }

    pub(super) async fn log_usage_backlog(
        &self,
        now: u64,
        schedule: &super::reporting::ReportSchedule,
    ) -> Result<()> {
        let store = self.store.clone();
        let issuer = self.authority.issuer()?;
        let backlog = tokio::task::spawn_blocking(move || store.usage_backlog(issuer)).await??;
        if let Some(backlog) = backlog {
            tracing::info!(
                event = "usage_backlog",
                node = ?self.signing_key.verifying_key().to_bytes(),
                ?issuer,
                head_slot = backlog.head_slot,
                head_age_secs = now.saturating_sub(backlog.head_created_at),
                queued_batches = backlog.batches,
                queued_record_bytes = backlog.record_bytes,
                truncated = backlog.truncated,
                waiting_for_cursor = schedule.is_waiting_for_cursor(),
                retry_attempts = schedule.usage_attempts(),
            );
        }
        Ok(())
    }

    pub(super) async fn needs_cursor_bootstrap(&self) -> Result<bool> {
        let issuer = self.authority.issuer()?;
        let store = self.store.clone();
        tokio::task::spawn_blocking(move || store.needs_usage_cursor_bootstrap(issuer)).await?
    }

    pub(super) async fn refresh(&self) -> Result<StatusRefresh, AuthorityError> {
        let acked_before = self.acked_epoch.load(Ordering::Acquire);
        let issuer = self.authority.issuer()?;
        let batch = self.status_batch(issuer, super::super::now().unsigned_abs())?;
        let (generation, reply, login) = self.report(&batch).await?;
        let ReportBody::Status {
            resident_accounts: accounts,
            ..
        } = &batch.body
        else {
            unreachable!("status_batch always builds ReportBody::Status");
        };
        let ReportResult::Status {
            entitlements,
            sync,
            policy,
            acknowledged_seq,
        } = reply.result
        else {
            return Err(AuthorityError::transient(anyhow::anyhow!(
                "expected node status"
            )));
        };
        if policy.version == 0
            || !super::lookup::valid_entitlements(&entitlements, accounts, reply.issued_at)
        {
            return Err(AuthorityError::transient(anyhow::anyhow!(
                "invalid node status"
            )));
        }
        let entitlement_count = entitlements.len();
        let persisted = self
            .persist_access(
                generation,
                crate::storage::AccessReport::Status {
                    policy,
                    acknowledged_seq,
                },
                entitlements,
            )
            .await?;
        self.node.usage.advance_settled_epoch(acked_before);
        self.node.access.observe_device_login(issuer, login);
        tracing::debug!(
            event = "authority_status_refreshed",
            node = ?batch.node,
            batch = ?batch.id,
            entitlements = entitlement_count,
            ?sync,
            policy_version = policy.version,
            acknowledged_seq,
            cursor_advanced = persisted.cursor_advanced,
        );
        Ok(StatusRefresh {
            disabled: policy.admission == windshare_relay_access::usage::Admission::Disabled,
            sync,
            cursor_advanced: persisted.cursor_advanced,
        })
    }

    async fn settle(
        &self,
        generation: Generation,
        slot: i64,
        seq: u64,
        snapshots: Vec<AccountEntitlement>,
    ) -> Result<bool> {
        let node = self.node.clone();
        let store = self.store.clone();
        tokio::task::spawn_blocking(move || {
            let _writer = node.lock_control()?;
            let now = super::super::now().unsigned_abs();
            let (update, has_more) = store.settle_usage(generation, slot, seq, snapshots, now)?;
            node.access.apply_access_update(update, now)?;
            Ok(has_more)
        })
        .await?
    }

    pub(super) async fn retry(&self) -> Result<BatchDelivery, AuthorityError> {
        let flushed_before = self.flushed_epoch.load(Ordering::Acquire);
        let store = self.store.clone();
        let issuer = self.authority.issuer()?;
        let node = self.signing_key.verifying_key().to_bytes();
        let pending =
            match tokio::task::spawn_blocking(move || store.next_usage_batch(issuer, node))
                .await??
            {
                NextUsageBatch::Ready(pending) => pending,
                NextUsageBatch::WaitingForCursor => return Ok(BatchDelivery::WaitingForCursor),
                NextUsageBatch::Empty => {
                    self.acked_epoch
                        .fetch_max(flushed_before, Ordering::Release);
                    return Ok(BatchDelivery::Idle);
                }
            };
        let ReportBody::Usage { records, .. } = &pending.batch.body else {
            unreachable!("only usage batches are queued")
        };
        let slot = pending.slot;
        let record_count = records.len();
        let (generation, reply, _) = self.report(&pending.batch).await?;
        match reply.result {
            ReportResult::UsageReceived { acknowledged_seq }
            | ReportResult::UsageSettled {
                acknowledged_seq, ..
            } => {
                if acknowledged_seq != pending.seq.get() {
                    return Err(AuthorityError::transient(anyhow::anyhow!(
                        "unexpected usage acknowledgement"
                    )));
                }
                let has_more = if let ReportResult::UsageSettled { balances, .. } = reply.result {
                    let snapshots = settlement_snapshots(records, reply.issued_at, balances)?;
                    let has_more = self
                        .settle(generation, slot, acknowledged_seq, snapshots)
                        .await?;
                    if !has_more {
                        self.acked_epoch
                            .fetch_max(flushed_before, Ordering::Release);
                        self.node.usage.advance_settled_epoch(flushed_before);
                    }
                    has_more
                } else {
                    self.persist_generation(generation).await?;
                    let store = self.store.clone();
                    let has_more = tokio::task::spawn_blocking(move || {
                        store.acknowledge_usage(issuer, slot, acknowledged_seq)
                    })
                    .await??;
                    if !has_more {
                        self.acked_epoch
                            .fetch_max(flushed_before, Ordering::Release);
                    }
                    has_more
                };
                tracing::info!(
                    event = "usage_batch_acknowledged",
                    batch = ?pending.batch.id,
                    node = ?pending.batch.node,
                    seq = pending.seq.get(),
                    records = record_count,
                    has_more,
                );
                Ok(BatchDelivery::Acknowledged { has_more })
            }
            ReportResult::UsageConflict { acknowledged_seq } => {
                if acknowledged_seq != pending.seq.get() {
                    return Err(AuthorityError::transient(anyhow::anyhow!(
                        "unexpected usage conflict acknowledgement"
                    )));
                }
                self.persist_generation(generation).await?;
                let store = self.store.clone();
                let slot = pending.slot;
                let seq = pending.seq;
                let outcome = tokio::task::spawn_blocking(move || {
                    store.quarantine_conflicting_usage(issuer, slot, seq)
                })
                .await??;
                if !outcome.has_more {
                    self.acked_epoch
                        .fetch_max(flushed_before, Ordering::Release);
                }
                if outcome.quarantined {
                    tracing::error!(
                        event = "usage_batch_quarantined",
                        slot = pending.slot,
                        batch = ?pending.batch.id,
                        ?issuer,
                        batch_node = ?pending.batch.node,
                        active_node = ?node,
                        seq = pending.seq.get(),
                        acknowledged_seq,
                        records = record_count,
                        reason = USAGE_SEQUENCE_CONFLICT_REASON,
                        has_more = outcome.has_more,
                    );
                }
                Ok(BatchDelivery::QuarantinedConflict {
                    has_more: outcome.has_more,
                })
            }
            ReportResult::Entitlements { .. } | ReportResult::Status { .. } => Err(
                AuthorityError::transient(anyhow::anyhow!("expected usage receipt")),
            ),
        }
    }
}

fn settlement_snapshots(
    records: &[UsageRecord],
    issued_at: u64,
    balances: Vec<SettlementBalance>,
) -> Result<Vec<AccountEntitlement>> {
    let accounts = priority_accounts(records, issued_at);
    anyhow::ensure!(
        !accounts.is_empty() && balances.len() == accounts.len(),
        "incomplete priority settlement"
    );
    accounts
        .into_iter()
        .zip(balances)
        .map(|(account, balance)| {
            let entitlement = balance.entitlement(issued_at);
            anyhow::ensure!(
                entitlement.valid_snapshot(issued_at),
                "invalid settlement snapshot"
            );
            Ok(AccountEntitlement {
                account,
                entitlement,
            })
        })
        .collect()
}
