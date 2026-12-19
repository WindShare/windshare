use crate::{
    Authority, Environment, Fault, Node, NodeLoadReport, Store,
    accounts::DailyUsageRecord,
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
    build::NodeBuild,
    revocations::{REVOCATIONS_REQUEST_DOMAIN, REVOCATIONS_RESPONSE_DOMAIN, RevocationRequest},
    trust,
    usage::{
        AccountEntitlement, Batch, Load, MAX_REPORT_BYTES, NodePolicy, RESPONSE_DOMAIN, Reply,
        ReportBody, ReportResult, SignedReply, SyncWatermarks, USAGE_DOMAIN, UsageRecord,
    },
};

enum ReportingNode {
    Enrolled(NodePolicy),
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
    pub fn usage(&mut self, signed: &[u8]) -> Result<SignedReply> {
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
        let policy = match reporting {
            ReportingNode::Enrolled(policy) => policy,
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
                return self.sign_reply(RESPONSE_DOMAIN, batch.node, batch.id, now, reply);
            }
        };

        let result = match &batch.body {
            ReportBody::EntitlementLookup { accounts } => {
                self.entitlement_lookup(batch.node, batch.id, accounts, now)?
            }
            ReportBody::Usage { seq, records } => {
                self.charge_usage(batch.node, batch.id, *seq, records, signed)?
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
                    resident_accounts,
                    policy,
                    acknowledged_seq,
                    now,
                )?;
                // Queued accounting batches can outlive several policy revisions.
                // Only the signed status round trip can acknowledge a drain.
                self.record_load(batch.node, batch.created_at, build.as_ref(), load, now)?;
                status
            }
        };
        self.sign_reply(RESPONSE_DOMAIN, batch.node, batch.id, now, result)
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
                ReportingNode::Enrolled(_)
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
            ReportingNode::Enrolled(enrolled.policy())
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

    fn charge_usage(
        &mut self,
        node: [u8; 32],
        batch_id: [u8; 16],
        seq: NonZeroU64,
        records: &[UsageRecord],
        signed: &[u8],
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
                    return Ok(ReportResult::UsageReceived {
                        acknowledged_seq: acknowledged,
                    });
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

        let limits = if records.iter().any(|r| !r.priority_intervals.is_empty()) {
            Some(self.settings()?)
        } else {
            None
        };
        for ((account, day), (bytes, intervals)) in charges {
            let reported_seconds: u64 = intervals.iter().map(|i| i.seconds()).sum();
            let usage_key = format!("{}/{day}", key("usage", &account));
            let mut usage = load::<DailyUsageRecord>(&self.store, &usage_key)?.unwrap_or_default();
            let previous = usage.priority_seconds;
            if usage.charge(bytes, intervals)? {
                save(&mut self.store, &usage_key, &usage)?;
            }
            if reported_seconds > 0
                && let Some(policy) = &limits
            {
                tracing::info!(
                    event = "account_priority_debited",
                    ?node,
                    batch = ?batch_id,
                    ?account,
                    day,
                    reported_seconds,
                    merged_delta_seconds = usage.priority_seconds.saturating_sub(previous),
                    total_priority_seconds = usage.priority_seconds,
                    remaining_priority_seconds = policy
                        .daily_priority_seconds
                        .saturating_sub(usage.priority_seconds),
                );
            }
        }
        // Keep a single per-node cursor so delayed head-of-line retries stay
        // idempotent without accumulating unbounded per-batch rows.
        save(&mut self.store, &cursor_key, &cursor)?;
        tracing::info!(
            event = "node_usage_applied",
            ?node,
            batch = ?batch_id,
            seq = cursor.seq,
            records = records.len(),
            duplicate = false,
        );
        Ok(ReportResult::UsageReceived {
            acknowledged_seq: cursor.seq,
        })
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

    fn record_load(
        &mut self,
        node: [u8; 32],
        created_at: u64,
        build: Option<&NodeBuild>,
        load_snapshot: &Load,
        now: u64,
    ) -> Result<()> {
        let load_key = key("node-load", &node);
        let previous = load::<NodeLoadReport>(&self.store, &load_key)?;
        let previous_build = previous.as_ref().and_then(|entry| entry.build.as_ref());
        // Only live status heartbeats reach this path; trust receipt order rather
        // than node wall clocks so backward NTP steps never hide drain progress,
        // and persist every heartbeat so Durable Object eviction never reverts
        // liveness or drain confirmation to a stale snapshot.
        let next = NodeLoadReport {
            created_at,
            reported_at: previous
                .as_ref()
                .map_or(now, |entry| now.max(entry.reported_at)),
            build: build.cloned(),
            load: load_snapshot.clone(),
            interval: previous
                .as_ref()
                .and_then(|entry| entry.interval_until(created_at, now, build, load_snapshot)),
        };
        save(&mut self.store, &load_key, &next)?;
        if previous_build != next.build.as_ref() {
            tracing::info!(
                event = "node_build_changed",
                ?node,
                previous = previous_build.map(ToString::to_string),
                current = next.build.as_ref().map(ToString::to_string),
            );
        }
        tracing::debug!(
            event = "node_load_recorded",
            ?node,
            created_at = next.created_at,
            reported_at = next.reported_at,
            previous_created_at = previous.as_ref().map(|r| r.created_at),
            previous_reported_at = previous.as_ref().map(|r| r.reported_at),
            wire_bytes = load_snapshot.wire_bytes,
            interval_seconds = next.interval.map(|s| s.seconds),
            average_egress_bps = next.interval.map(|s| s.average_egress_bps),
            interval_refusals = next.interval.map(|s| s.admission_refusals),
            build = next.build.as_ref().map(ToString::to_string)
        );
        Ok(())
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
