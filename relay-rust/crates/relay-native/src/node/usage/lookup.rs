use super::{
    Reporter,
    backoff::{AuthorityError, Backoff, BackoffPolicy, FailureClass},
};
use crate::storage::AccessReport;
use anyhow::ensure;
use std::{collections::BTreeSet, sync::Mutex, time::Duration};
use tokio::{sync::Notify, time::Instant};
use windshare_relay_access::{
    AccountId,
    trust::CLOCK_SKEW,
    usage::{AccountEntitlement, Batch, ReportBody, ReportResult, STATUS_BATCH_ENTRIES},
};

const DEBOUNCE: Duration = Duration::from_millis(150);
const COOLDOWN: Duration = Duration::from_secs(6);
const STATUS_LEAD: Duration = Duration::from_secs(5);

#[derive(Default)]
pub(super) struct Requests {
    accounts: Mutex<BTreeSet<AccountId>>,
    pub(super) wake: Notify,
}

impl Requests {
    pub(super) fn request(&self, account: AccountId) {
        let mut accounts = self.accounts.lock().expect("entitlement requests");
        let idle = accounts.is_empty();
        if accounts.len() < STATUS_BATCH_ENTRIES && accounts.insert(account) && idle {
            self.wake.notify_one();
        }
    }

    pub(super) fn take(&self) -> Vec<AccountId> {
        std::mem::take(&mut *self.accounts.lock().expect("entitlement requests"))
            .into_iter()
            .collect()
    }
}

#[derive(Clone, Copy, Debug)]
pub(super) struct LookupSchedule {
    pub(super) due: Option<Instant>,
    allowed_at: Instant,
    backoff: Backoff,
    disabled: bool,
}

impl LookupSchedule {
    pub(super) const fn new(start: Instant) -> Self {
        Self {
            due: None,
            allowed_at: start,
            backoff: Backoff::new(BackoffPolicy::FAST_RETRY),
            disabled: false,
        }
    }

    pub(super) fn wake(&mut self, now: Instant) {
        self.due
            .get_or_insert_with(|| (now + DEBOUNCE).max(self.allowed_at));
    }

    pub(super) const fn status(&mut self, disabled: bool) {
        self.disabled = disabled;
    }

    pub(super) fn may_send(&mut self, now: Instant, status: Instant, backed_off: bool) -> bool {
        if self.due.is_none_or(|at| at > now) {
            return false;
        }
        self.due = None;
        !self.disabled && !backed_off && now >= self.allowed_at && status > now + STATUS_LEAD
    }

    pub(super) fn finish(&mut self, now: Instant, result: &Result<(), AuthorityError>) {
        let delay = match result {
            Ok(()) => {
                self.backoff.reset();
                COOLDOWN
            }
            Err(error) => {
                self.disabled |= error.class == FailureClass::Unauthorized;
                self.backoff
                    .record_failure(error.class, error.retry_after)
                    .max(COOLDOWN)
            }
        };
        self.allowed_at = now + delay;
    }
}

pub(super) fn valid_entitlements(
    entries: &[AccountEntitlement],
    accounts: &[AccountId],
    issued_at: u64,
) -> bool {
    entries.len() <= accounts.len()
        && entries
            .windows(2)
            .all(|pair| pair[0].account < pair[1].account)
        && entries.iter().all(|e| {
            e.entitlement.valid_snapshot(issued_at) && accounts.binary_search(&e.account).is_ok()
        })
}

impl Reporter {
    pub(super) async fn lookup(&self, accounts: &[AccountId]) -> Result<(), AuthorityError> {
        let batch = Batch {
            id: super::super::identity::random()?,
            node: self.signing_key.verifying_key().to_bytes(),
            issuer: self.authority.issuer()?,
            created_at: super::super::now().unsigned_abs(),
            body: ReportBody::EntitlementLookup {
                accounts: accounts.to_vec(),
            },
        };
        let (generation, reply, _) = self.report(&batch).await?;
        let ReportResult::Entitlements { entitlements } = reply.result else {
            return Err(AuthorityError::transient(anyhow::anyhow!(
                "expected entitlement lookup"
            )));
        };
        validate_lookup(
            &entitlements,
            accounts,
            reply.issued_at,
            super::super::now().unsigned_abs(),
        )?;
        let refreshed = self
            .persist_access(generation, AccessReport::Entitlements, entitlements)
            .await?;
        tracing::debug!(event = "stale_entitlement_refreshed", node = ?batch.node, batch = ?batch.id,
            accounts = accounts.len(), refreshed);
        Ok(())
    }
}

fn validate_lookup(
    entries: &[AccountEntitlement],
    accounts: &[AccountId],
    issued_at: u64,
    now: u64,
) -> anyhow::Result<()> {
    ensure!(
        issued_at.abs_diff(now) <= CLOCK_SKEW && valid_entitlements(entries, accounts, issued_at),
        "invalid entitlement lookup"
    );
    Ok(())
}
