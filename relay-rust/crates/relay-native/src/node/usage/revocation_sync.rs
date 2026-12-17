use super::{
    Reporter,
    backoff::{AuthorityError, BackoffPolicy},
    sync::{StatusSignal, SyncSession, SyncStream},
};
use crate::node::access::RevocationState;
use anyhow::{Result, anyhow, ensure};
use std::collections::BTreeMap;
use tokio::sync::watch;
use windshare_relay_access::{
    CredentialId, Issuer,
    revocations::{
        PAGE_ENTRIES, REVOCATIONS_REQUEST_DOMAIN, REVOCATIONS_RESPONSE_DOMAIN, RevocationBody,
        RevocationRequest, RevocationResult, RevokedCredential,
    },
    ticket::TICKET_LIFETIME,
    trust::CLOCK_SKEW,
    usage::STATUS_BATCH_ENTRIES,
};
use windshare_relay_core::lifecycle::SENDER_GRACE;

const LOCAL_REVOCATION_GRACE_MARGIN: u64 = 5 * 60;

const fn grace_expiry(now: u64) -> u64 {
    now.saturating_add(SENDER_GRACE.as_secs())
        .saturating_add(LOCAL_REVOCATION_GRACE_MARGIN)
}

// Check queries permanent credential state, which can hit credentials revoked after
// floor_seq whose tickets are still usable if the follow-up Pull stalls. Retain them
// across the full ticket validity window so housekeeping cannot prune them early.
const fn check_expiry(now: u64) -> u64 {
    let ticket_window = now
        .saturating_add(TICKET_LIFETIME)
        .saturating_add(CLOCK_SKEW);
    let grace = grace_expiry(now);
    if ticket_window > grace {
        ticket_window
    } else {
        grace
    }
}

fn page_delta(
    local: u64,
    entries: Vec<RevokedCredential>,
    more: bool,
    now: u64,
) -> Result<RevocationState> {
    // A pull is only sent with outstanding work. Empty successes would hot-loop.
    ensure!(
        !entries.is_empty()
            && entries.len() <= PAGE_ENTRIES
            && (!more || entries.len() == PAGE_ENTRIES),
        "invalid revocation page size"
    );
    let mut page = RevocationState {
        seq: local,
        credentials: BTreeMap::new(),
    };
    let minimum = grace_expiry(now);
    for entry in entries {
        ensure!(
            entry.seq > page.seq && entry.credential != [0; 16],
            "invalid revocation entry"
        );
        page.seq = entry.seq;
        let expiry = page.credentials.entry(entry.credential).or_default();
        *expiry = (*expiry).max(entry.expires_at).max(minimum);
    }
    Ok(page)
}

fn checked_subset(
    requested: &[CredentialId],
    result: RevocationResult,
) -> Result<Vec<CredentialId>> {
    let RevocationResult::Checked { revoked } = result else {
        return Err(anyhow!("expected credential check"));
    };
    ensure!(
        revoked.len() <= requested.len()
            && revoked.windows(2).all(|pair| pair[0] < pair[1])
            && revoked.iter().all(|id| requested.binary_search(id).is_ok()),
        "invalid credential check"
    );
    Ok(revoked)
}

impl Reporter {
    pub(super) async fn sync_revocations(
        &self,
        mut signals: watch::Receiver<StatusSignal>,
        policy: BackoffPolicy,
    ) {
        let issuer = self.authority.issuer().expect("validated authority issuer");
        while let Some(mut session) = SyncSession::begin(
            &mut signals,
            self.node.access.revocation_seq(issuer),
            policy,
        )
        .await
        {
            loop {
                let local = self.node.access.revocation_seq(issuer);
                if session.pending(local).is_none() {
                    break;
                }
                match self.pull_revocations(issuer, local).await {
                    Ok(target) => session.progress(target),
                    Err(error) => session.retry(SyncStream::Revocations, issuer, error).await,
                }
            }
        }
    }

    async fn revocation_request(
        &self,
        issuer: Issuer,
        body: RevocationBody,
    ) -> Result<RevocationResult, AuthorityError> {
        let request = RevocationRequest {
            id: super::super::identity::random()?,
            issuer,
            node: self.signing_key.verifying_key().to_bytes(),
            body,
        };
        let (signed, _) = self
            .post("/v1/node/revocations", REVOCATIONS_REQUEST_DOMAIN, &request)
            .await?;
        let (generation, reply) = self.node.access.verify_reply(
            signed,
            issuer,
            request.node,
            request.id,
            super::super::now().unsigned_abs(),
            REVOCATIONS_RESPONSE_DOMAIN,
        )?;
        self.persist_generation(generation).await?;
        Ok(reply.result)
    }

    async fn pull_revocations(
        &self,
        issuer: Issuer,
        local_seq: u64,
    ) -> Result<u64, AuthorityError> {
        let response = self
            .revocation_request(
                issuer,
                RevocationBody::Pull {
                    since_seq: local_seq,
                },
            )
            .await?;
        let (delta, target) = match response {
            RevocationResult::Page { entries, more } => {
                let page =
                    page_delta(local_seq, entries, more, super::super::now().unsigned_abs())?;
                let target = page
                    .seq
                    .checked_add(u64::from(more))
                    .ok_or_else(|| anyhow!("revocation sequence overflow"))?;
                (page, target)
            }
            RevocationResult::Gap {
                floor_seq,
                head_seq,
            } => {
                if floor_seq <= local_seq || head_seq < floor_seq {
                    return Err(AuthorityError::transient(anyhow!("invalid revocation gap")));
                }
                (
                    self.reconcile_gap(issuer, local_seq, floor_seq).await?,
                    head_seq,
                )
            }
            RevocationResult::Checked { .. } => {
                return Err(AuthorityError::transient(anyhow!(
                    "expected revocation page"
                )));
            }
        };
        let access = self.node.access.clone();
        let store = self.store.clone();
        let count = delta.credentials.len();
        let to_seq = delta.seq;
        let woke_actors = tokio::task::spawn_blocking(move || {
            access.apply_revocations(issuer, delta, |page| store.save_revocations(issuer, page))
        })
        .await??;
        tracing::info!(
            event = "revocation_page_applied",
            ?issuer,
            from_seq = local_seq,
            to_seq,
            count,
            woke_actors
        );
        Ok(target)
    }

    async fn reconcile_gap(
        &self,
        issuer: Issuer,
        local_seq: u64,
        floor_seq: u64,
    ) -> Result<RevocationState, AuthorityError> {
        let residents: Vec<_> = self
            .node
            .access
            .resident_credentials(issuer, self.store.resident_inventory())
            .into_iter()
            .collect();
        let mut revoked = Vec::new();
        // Do not checkpoint a partial Check. Every resident must be covered
        // before skipping the expired prefix, including shares awaiting recovery.
        for batch in residents.chunks(STATUS_BATCH_ENTRIES) {
            let result = self
                .revocation_request(
                    issuer,
                    RevocationBody::Check {
                        credentials: batch.to_vec(),
                    },
                )
                .await?;
            revoked.extend(checked_subset(batch, result)?);
        }
        // Fresh or idle nodes skipping expired history need no Check calls; only warn
        // when live or recoverable residents had to be reconciled across an outage gap.
        if residents.is_empty() {
            tracing::info!(
                event = "revocation_gap_detected",
                ?issuer,
                local_seq,
                floor_seq,
                resident_credentials = 0usize,
                revoked_found = 0usize
            );
        } else {
            tracing::warn!(
                event = "revocation_gap_detected",
                ?issuer,
                local_seq,
                floor_seq,
                resident_credentials = residents.len(),
                revoked_found = revoked.len()
            );
        }
        let expiry = check_expiry(super::super::now().unsigned_abs());
        Ok(RevocationState {
            seq: floor_seq,
            credentials: revoked.into_iter().map(|id| (id, expiry)).collect(),
        })
    }

    pub(super) async fn prune_revocations(&self, now: u64) -> Result<()> {
        let access = &self.node.access;
        if !access.has_expired_revocations(now)
            || access
                .expired_unprotected_revocations(now, self.store.resident_inventory())
                .0
                .is_empty()
        {
            return Ok(());
        }
        let store = self.store.clone();
        let access = access.clone();
        tokio::task::spawn_blocking(move || {
            access.prune_revocations(
                now,
                || store.resident_inventory(),
                |expired| store.delete_revocations(expired, now),
            )
        })
        .await?
    }
}
