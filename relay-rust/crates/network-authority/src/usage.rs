pub mod daily;

use crate::{
    Authority, Environment, Fault, LoadInterval, Node, NodeHeartbeat, Store,
    accounts::DailyUsageRecord,
    fleet::{NodeState, topology::Role},
    store::{key, load, save},
};
use anyhow::{Result, anyhow, ensure};
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use serde::{Deserialize, Serialize, de::DeserializeOwned};
use sha2::{Digest, Sha256};
use std::{
    collections::{BTreeMap, BTreeSet},
    num::NonZeroU64,
};
use windshare_relay_access::{
    AccountId, Issuer,
    blocks::{self, PageRequest},
    revocations::{REVOCATIONS_REQUEST_DOMAIN, REVOCATIONS_RESPONSE_DOMAIN, RevocationRequest},
    trust,
    usage::{
        AccountEntitlement, Batch, MAX_REPORT_BYTES, NodePolicy, RESPONSE_DOMAIN, Reply,
        ReportBody, ReportResult, SettlementBalance, SignedReply, SyncWatermarks, USAGE_DOMAIN,
        UsageRecord, priority_accounts,
    },
};

/// Only the signed reply goes on the wire. Publish the sample after storage commits.
#[derive(Debug)]
pub struct UsageOutcome {
    pub reply: SignedReply,
    pub relay: Option<RelaySample>,
}

#[derive(Clone, Copy, Debug)]
pub struct RelaySample {
    pub node: [u8; 32],
    pub created_at: u64,
    pub reported_at: u64,
    pub active_sessions: u64,
    pub interval: Option<LoadInterval>,
}

enum ReportingNode {
    Enrolled {
        policy: NodePolicy,
        enabled_relay: bool,
    },
    Retired(NodePolicy),
}

/// Per-node monotonic accounting cursor replacing unbounded per-batch receipts.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize, Deserialize)]
struct UsageCursor {
    seq: u64,
    digest: [u8; 32],
}

enum CursorTransition {
    Duplicate(u64),
    Conflict(u64),
    Advance {
        cursor_key: String,
        cursor: UsageCursor,
    },
}

impl<R: Store, E: Environment> Authority<R, E> {
    /// # Errors
    /// Refuses unauthenticated nodes, out-of-order usage sequences, invalid records,
    /// or storage failures.
    pub fn usage(&mut self, signed: &[u8]) -> Result<UsageOutcome> {
        let batch: Batch = parse_signed(signed)?;
        let now = self.environment.now();
        ensure!(batch.valid(), Fault::Invalid);
        let reporting = self.authenticate_node(batch.issuer, batch.node, USAGE_DOMAIN, signed)?;
        // Queued accounting batches can arrive after an outage, so only future
        // skew is bounded. Live status heartbeats and entitlement lookups must
        // sit within the symmetric clock-skew window so stale signed requests
        // cannot be replayed.
        let (usage, fresh) = match &batch.body {
            ReportBody::Usage { .. } => (
                true,
                batch.created_at <= now.saturating_add(trust::CLOCK_SKEW),
            ),
            ReportBody::Status { .. } | ReportBody::EntitlementLookup { .. } => {
                (false, batch.created_at.abs_diff(now) <= trust::CLOCK_SKEW)
            }
        };
        if !fresh {
            tracing::warn!(
                event = "node_report_clock_skew",
                node = ?batch.node,
                batch = ?batch.id,
                usage,
                created_at = batch.created_at,
                now,
                max_skew = trust::CLOCK_SKEW,
            );
            return Err(Fault::Invalid.into());
        }
        let (policy, enabled_relay) = match reporting {
            ReportingNode::Enrolled {
                policy,
                enabled_relay,
            } => (policy, enabled_relay),
            ReportingNode::Retired(policy) => {
                // An offline node may first learn of an early cutoff after removal.
                // Give it the final policy without granting access to any user records,
                // while keeping its monotonic usage cursor in sync in case the same
                // node key is later re-enrolled.
                let reply = match &batch.body {
                    ReportBody::EntitlementLookup { accounts } => {
                        tracing::debug!(
                            event = "node_entitlement_lookup_denied",
                            node = ?batch.node,
                            batch = ?batch.id,
                            requested = accounts.len(),
                            reason = "node_unregistered",
                        );
                        return Err(Fault::Denied {
                            reason: "node_unregistered".into(),
                        }
                        .into());
                    }
                    ReportBody::Usage { seq, records } => self.acknowledge_retired_usage(
                        batch.node,
                        batch.id,
                        *seq,
                        records.len(),
                        signed,
                    )?,
                    ReportBody::Status { .. } => ReportResult::Status {
                        entitlements: vec![],
                        sync: None,
                        policy,
                        acknowledged_seq: self.usage_cursor_seq(&batch.node)?,
                    },
                };
                return Ok(UsageOutcome {
                    reply: self.sign_reply(RESPONSE_DOMAIN, batch.node, batch.id, now, reply)?,
                    relay: None,
                });
            }
        };

        let mut relay = None;
        let result = match batch.body {
            ReportBody::EntitlementLookup { accounts } => {
                self.entitlement_lookup(batch.node, batch.id, &accounts, now)?
            }
            ReportBody::Usage { seq, records } => {
                self.charge_usage(batch.node, batch.id, seq, &records, signed, now)?
            }
            ReportBody::Status {
                resident_accounts,
                build,
                load,
            } => {
                let acknowledged_seq = self.usage_cursor_seq(&batch.node)?;
                let status = self.status(
                    batch.node,
                    batch.id,
                    &resident_accounts,
                    policy,
                    acknowledged_seq,
                    now,
                )?;
                // Queued accounting batches can outlive several policy revisions.
                // Only the signed status round trip can acknowledge a drain.
                let report = self.record_heartbeat(
                    batch.node,
                    NodeHeartbeat {
                        created_at: batch.created_at,
                        reported_at: now,
                        build,
                        load,
                    },
                )?;
                if enabled_relay && report.heartbeat.reported_at == now {
                    relay = Some(RelaySample {
                        node: batch.node,
                        created_at: batch.created_at,
                        reported_at: now,
                        active_sessions: report.heartbeat.load.active_sessions,
                        interval: report.interval,
                    });
                }
                status
            }
        };
        Ok(UsageOutcome {
            reply: self.sign_reply(RESPONSE_DOMAIN, batch.node, batch.id, now, result)?,
            relay,
        })
    }

    /// # Errors
    /// Requires a valid signature from a registered node and readable blocks.
    pub fn block_page(&self, signed: &[u8]) -> Result<SignedReply> {
        let request: PageRequest = parse_signed(signed)?;
        ensure!(request.id != [0; 16], Fault::Invalid);
        self.require_enrolled(
            request.issuer,
            request.node,
            blocks::BLOCKS_REQUEST_DOMAIN,
            signed,
        )?;
        let result = self.block_page_at(request.version, request.after)?;
        self.sign_reply(
            blocks::BLOCKS_RESPONSE_DOMAIN,
            request.node,
            request.id,
            self.environment.now(),
            result,
        )
    }

    /// # Errors
    /// Only enrolled nodes can pull the log or check resident credentials.
    pub fn revocations(&self, signed: &[u8]) -> Result<SignedReply> {
        let request: RevocationRequest = parse_signed(signed)?;
        ensure!(request.valid(), Fault::Invalid);
        self.require_enrolled(
            request.issuer,
            request.node,
            REVOCATIONS_REQUEST_DOMAIN,
            signed,
        )?;
        let result = self.revocation_result(request.node, request.body)?;
        self.sign_reply(
            REVOCATIONS_RESPONSE_DOMAIN,
            request.node,
            request.id,
            self.environment.now(),
            result,
        )
    }

    fn require_enrolled(
        &self,
        issuer: Issuer,
        node: [u8; 32],
        domain: &[u8],
        signed: &[u8],
    ) -> Result<()> {
        ensure!(
            matches!(
                self.authenticate_node(issuer, node, domain, signed)?,
                ReportingNode::Enrolled { .. }
            ),
            Fault::Denied {
                reason: "node_unregistered".into()
            }
        );
        Ok(())
    }

    fn authenticate_node(
        &self,
        issuer: Issuer,
        node: [u8; 32],
        domain: &[u8],
        signed: &[u8],
    ) -> Result<ReportingNode> {
        ensure!(issuer == self.signing.generation.issuer, Fault::Invalid);
        let reporter = if let Some(enrolled) = load::<Node>(&self.store, &key("node", &node))? {
            ReportingNode::Enrolled {
                policy: enrolled.policy(),
                // Draining relays can still carry existing sessions.
                enabled_relay: enrolled.state() != NodeState::Disabled
                    && enrolled.spec.roles.contains(&Role::Relay),
            }
        } else {
            let policy =
                load(&self.store, &key("retired-node", &node))?.ok_or_else(|| Fault::Denied {
                    reason: "node_unregistered".into(),
                })?;
            ReportingNode::Retired(policy)
        };
        trust::verify(domain, signed, &node).map_err(|_| Fault::Denied {
            reason: "node_signature".into(),
        })?;
        Ok(reporter)
    }

    fn sign_reply(
        &self,
        domain: &[u8],
        node: [u8; 32],
        request: [u8; 16],
        now: u64,
        result: impl Serialize,
    ) -> Result<SignedReply> {
        let reply = Reply {
            request,
            node,
            issuer: self.signing.generation.issuer,
            generation: self.signing.generation.number,
            issued_at: now,
            result,
        };
        let response = SignedReply {
            certificate: self.signing.certificate.clone(),
            body: URL_SAFE_NO_PAD.encode(trust::sign(
                domain,
                &serde_json::to_vec(&reply)?,
                &self.signing.key,
            )),
        };
        // Certificate and signed body are base64url, so the JSON envelope adds only fixed overhead.
        let bytes = response.body.len()
            + response.certificate.len()
            + br#"{"certificate":"","body":""}"#.len();
        ensure!(
            bytes <= MAX_REPORT_BYTES,
            "oversized signed authority response"
        );
        Ok(response)
    }

    fn usage_cursor_seq(&self, node: &[u8; 32]) -> Result<u64> {
        Ok(
            load::<UsageCursor>(&self.store, &key("usage-cursor", node))?
                .map_or(0, |cursor| cursor.seq),
        )
    }

    fn check_usage_cursor(
        &self,
        node: [u8; 32],
        batch_id: [u8; 16],
        seq: NonZeroU64,
        signed: &[u8],
        retired: bool,
    ) -> Result<CursorTransition> {
        let cursor_key = key("usage-cursor", &node);
        let cursor = load::<UsageCursor>(&self.store, &cursor_key)?;
        let acknowledged = cursor.map_or(0, |entry| entry.seq);

        if let Some(previous) = cursor
            && previous.seq == seq.get()
        {
            let digest: [u8; 32] = Sha256::digest(signed).into();
            if previous.digest != digest {
                tracing::warn!(
                    event = "node_usage_sequence_conflict",
                    ?node,
                    batch = ?batch_id,
                    seq = seq.get(),
                    acknowledged_seq = acknowledged,
                    retired,
                );
                // Return a signed conflict instead of unsigned 400 so the node can
                // distinguish a diverged batch at `seq == acknowledged` from an
                // idempotent retry and quarantine it without head-of-line deadlock.
                return Ok(CursorTransition::Conflict(acknowledged));
            }
            return Ok(CursorTransition::Duplicate(acknowledged));
        }

        if acknowledged.checked_add(1) != Some(seq.get()) {
            let reason = if seq.get() < acknowledged {
                "stale_sequence"
            } else {
                "sequence_gap"
            };
            tracing::warn!(
                event = "node_usage_sequence_rejected",
                ?node,
                batch = ?batch_id,
                seq = seq.get(),
                acknowledged_seq = acknowledged,
                reason,
                retired,
            );
            return Err(Fault::Invalid.into());
        }

        let digest: [u8; 32] = Sha256::digest(signed).into();
        Ok(CursorTransition::Advance {
            cursor_key,
            cursor: UsageCursor {
                seq: seq.get(),
                digest,
            },
        })
    }

    fn acknowledge_retired_usage(
        &mut self,
        node: [u8; 32],
        batch_id: [u8; 16],
        seq: NonZeroU64,
        records: usize,
        signed: &[u8],
    ) -> Result<ReportResult> {
        // Share strict cursor validation with `charge_usage` so retired nodes
        // never receive signed acknowledgements ahead of persisted state, while
        // skipping account lookups and billing.
        let (acknowledged, duplicate) =
            match self.check_usage_cursor(node, batch_id, seq, signed, true)? {
                CursorTransition::Conflict(acknowledged_seq) => {
                    return Ok(ReportResult::UsageConflict { acknowledged_seq });
                }
                CursorTransition::Duplicate(acknowledged) => (acknowledged, true),
                CursorTransition::Advance { cursor_key, cursor } => {
                    save(&mut self.store, &cursor_key, &cursor)?;
                    (cursor.seq, false)
                }
            };
        tracing::info!(
            event = "node_retired_usage_acknowledged",
            ?node,
            batch = ?batch_id,
            seq = acknowledged,
            records,
            duplicate,
        );
        Ok(ReportResult::UsageReceived {
            acknowledged_seq: acknowledged,
        })
    }

    fn retry_receipt(
        &self,
        acknowledged: u64,
        records: &[UsageRecord],
        observed_at: u64,
    ) -> Result<ReportResult> {
        // A retry can follow a lost response or a restart. Re-read the
        // current balances without replaying the charge or retaining receipts.
        let accounts = priority_accounts(records, observed_at);
        let mut balances = Vec::with_capacity(accounts.len());
        if !accounts.is_empty() {
            let policy = self.entitlement_policy(observed_at)?;
            for account in accounts {
                let usage = self.daily_usage(&account, policy.day)?;
                balances.push(policy.evaluate(&usage)?.into());
            }
        }
        Ok(receipt(acknowledged, balances))
    }

    fn charge_usage(
        &mut self,
        node: [u8; 32],
        batch_id: [u8; 16],
        seq: NonZeroU64,
        records: &[UsageRecord],
        signed: &[u8],
        observed_at: u64,
    ) -> Result<ReportResult> {
        let (cursor_key, cursor) =
            match self.check_usage_cursor(node, batch_id, seq, signed, false)? {
                CursorTransition::Conflict(acknowledged_seq) => {
                    return Ok(ReportResult::UsageConflict { acknowledged_seq });
                }
                CursorTransition::Duplicate(acknowledged) => {
                    tracing::info!(
                        event = "node_usage_applied",
                        ?node,
                        batch = ?batch_id,
                        seq = acknowledged,
                        records = records.len(),
                        duplicate = true,
                    );
                    return self.retry_receipt(acknowledged, records, observed_at);
                }
                CursorTransition::Advance { cursor_key, cursor } => (cursor_key, cursor),
            };

        let mut charges = BTreeMap::new();
        for record in records {
            let (bytes, intervals) = charges
                .entry((record.account, record.day))
                .or_insert((0u64, Vec::new()));
            *bytes = bytes
                .checked_add(record.bytes)
                .ok_or_else(|| anyhow!("usage overflow"))?;
            intervals.extend_from_slice(&record.priority_intervals);
        }
        // Validate all referenced accounts before writing anything for this report.
        let unique_accounts: BTreeSet<_> = charges.keys().map(|&(account, _)| account).collect();
        for account in unique_accounts {
            ensure!(
                self.store.exists(&key("account", &account))?,
                Fault::Invalid
            );
        }

        let limits = self.settings()?;
        // Byte-only traffic has no priority reservations to settle. Keep its
        // read budget independent of the allowance revision.
        let today = observed_at / windshare_relay_access::entitlement::DAY_SECONDS;
        let policy = charges
            .iter()
            .any(|((_, day), (_, intervals))| *day == today && !intervals.is_empty())
            .then(|| self.entitlement_policy_for(observed_at, &limits))
            .transpose()?;
        let mut balances = Vec::new();
        let mut totals = daily::BatchTotals::new(observed_at);
        for ((account, day), (bytes, intervals)) in charges {
            let reported_ms: u64 = intervals.iter().map(|i| i.duration_ms()).sum();
            let usage_key = format!("{}/{day}", key("usage", &account));
            let mut usage = load::<DailyUsageRecord>(&self.store, &usage_key)?.unwrap_or_default();
            let previous_ms = usage.priority_ms;
            let previous_bytes = usage.bytes;
            let charge = usage.charge(bytes, intervals)?;
            if charge.changed {
                save(&mut self.store, &usage_key, &usage)?;
                totals.record(day, previous_bytes, bytes);
            }
            if reported_ms > 0 {
                // BTreeMap order matches priority_accounts, even for split records.
                if let Some(policy) = policy
                    && day == policy.day
                {
                    balances.push(policy.evaluate(&usage)?.into());
                }
                tracing::info!(
                    event = "account_priority_debited",
                    ?node,
                    batch = ?batch_id,
                    ?account,
                    day,
                    reported_ms,
                    closed_history_gaps = charge.closed_gaps,
                    unbilled_history_gap_ms = charge.closed_gap_ms,
                    merged_delta_ms = usage.priority_ms.saturating_sub(previous_ms),
                    total_priority_ms = usage.priority_ms,
                    remaining_priority_seconds = limits.daily_priority_seconds.saturating_sub(usage.priority_seconds()),
                );
            }
            let priority_limit_ms =
                limits.daily_priority_seconds * windshare_relay_access::usage::MILLIS_PER_SECOND;
            let priority_spent =
                previous_ms < priority_limit_ms && usage.priority_ms >= priority_limit_ms;
            let data_spent =
                previous_bytes < limits.daily_bytes && usage.bytes >= limits.daily_bytes;
            if priority_spent || data_spent {
                tracing::info!(
                    event = "account_allowance_exhausted",
                    issuer = ?self.signing.generation.issuer, ?node, batch = ?batch_id, ?account, day,
                    observed_at, priority_spent, data_spent,
                    excess_priority_ms = usage.priority_ms.saturating_sub(priority_limit_ms),
                    excess_bytes = usage.bytes.saturating_sub(limits.daily_bytes),
                );
            }
        }
        let summary_days = totals.apply(&mut self.store)?;
        // Keep a single per-node cursor so delayed head-of-line retries stay
        // idempotent without accumulating unbounded per-batch rows.
        save(&mut self.store, &cursor_key, &cursor)?;
        tracing::info!(
            event = "node_usage_applied",
            ?node,
            batch = ?batch_id,
            seq = cursor.seq,
            records = records.len(),
            summary_days,
            duplicate = false,
        );
        Ok(receipt(cursor.seq, balances))
    }

    fn entitlement_lookup(
        &self,
        node: [u8; 32],
        batch_id: [u8; 16],
        accounts: &[AccountId],
        now: u64,
    ) -> Result<ReportResult> {
        let entitlements = self.entitlements(accounts, now)?;
        tracing::debug!(
            event = "node_entitlement_lookup_served",
            ?node,
            batch = ?batch_id,
            requested = accounts.len(),
            entitlements = entitlements.len(),
        );
        Ok(ReportResult::Entitlements { entitlements })
    }

    fn status(
        &self,
        node: [u8; 32],
        batch_id: [u8; 16],
        resident_accounts: &[AccountId],
        policy: NodePolicy,
        acknowledged_seq: u64,
        now: u64,
    ) -> Result<ReportResult> {
        let entitlements = self.entitlements(resident_accounts, now)?;
        let block_version = self.block_version()?;
        let revocation_seq = self.revocation_seq()?;
        tracing::debug!(
            event = "node_status_served",
            ?node,
            batch = ?batch_id,
            entitlements = entitlements.len(),
            block_version, revocation_seq,
            policy_version = policy.version,
            acknowledged_seq,
        );
        Ok(ReportResult::Status {
            entitlements,
            sync: Some(SyncWatermarks {
                block_version,
                revocation_seq,
            }),
            policy,
            acknowledged_seq,
        })
    }

    fn entitlements(
        &self,
        resident_accounts: &[AccountId],
        now: u64,
    ) -> Result<Vec<AccountEntitlement>> {
        let accounts: BTreeSet<_> = resident_accounts.iter().copied().collect();
        let mut entitlements = Vec::with_capacity(accounts.len());
        if !accounts.is_empty() {
            // Read global allowance policy once per status transaction and reuse `now`
            // from `Reply.issued_at` so every returned snapshot satisfies `valid_snapshot`.
            let allowance = self.entitlement_policy(now)?;
            for account in accounts {
                if self.store.exists(&key("account", &account))? {
                    let usage = self.daily_usage(&account, allowance.day)?;
                    entitlements.push(AccountEntitlement {
                        account,
                        entitlement: allowance.evaluate(&usage)?,
                    });
                }
            }
        }
        Ok(entitlements)
    }
}

fn receipt(acknowledged_seq: u64, balances: Vec<SettlementBalance>) -> ReportResult {
    if balances.is_empty() {
        ReportResult::UsageReceived { acknowledged_seq }
    } else {
        ReportResult::UsageSettled {
            acknowledged_seq,
            balances,
        }
    }
}

fn parse_signed<T: DeserializeOwned>(signed: &[u8]) -> Result<T> {
    const SIGNATURE_BYTES: usize = 64;
    ensure!(
        (SIGNATURE_BYTES..=MAX_REPORT_BYTES).contains(&signed.len()),
        Fault::Invalid
    );
    serde_json::from_slice(&signed[..signed.len() - SIGNATURE_BYTES]).map_err(|error| {
        tracing::warn!(
            event = "node_report_decode_failed",
            bytes = signed.len(),
            %error,
        );
        Fault::Invalid.into()
    })
}
