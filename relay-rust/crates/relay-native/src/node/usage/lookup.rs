use super::{
    Reporter,
    backoff::{AuthorityError, Backoff, BackoffPolicy, FailureClass},
    reporting::ReportClock,
};
use crate::storage::AccessReport;
use anyhow::ensure;
use std::{
    collections::{HashSet, VecDeque},
    sync::{Mutex, atomic::Ordering},
    time::Duration,
};
use tokio::{sync::Notify, time::Instant};
use windshare_relay_access::{
    AccountId, Issuer,
    entitlement::Allowance,
    trust::CLOCK_SKEW,
    usage::{AccountEntitlement, Batch, ReportBody, ReportResult, STATUS_BATCH_ENTRIES},
};

#[cfg(test)]
#[path = "lookup_tests.rs"]
mod tests;

const DEBOUNCE: Duration = Duration::from_millis(150);
const COOLDOWN: Duration = Duration::from_secs(6);
const STATUS_LEAD: Duration = Duration::from_secs(5);
// Absorb roughly one healthy heartbeat of churn at the current lookup cadence.
// This bounds node memory even when the authority is offline.
const MAX_OUTSTANDING_ACCOUNTS: usize = 8_192;

#[derive(Default)]
struct Queue {
    waiting: VecDeque<AccountId>,
    // A checkout moves IDs out of the FIFO but retains their slots through persistence.
    outstanding: HashSet<AccountId>,
    saturation_reported: bool,
}

#[derive(Default)]
pub(super) struct Requests {
    queue: Mutex<Queue>,
    pub(super) wake: Notify,
}

impl Requests {
    pub(super) fn enqueue(&self, issuer: Issuer, account: AccountId) {
        let mut queue = self.queue.lock().expect("entitlement requests");
        if queue.outstanding.len() == MAX_OUTSTANDING_ACCOUNTS {
            if !queue.saturation_reported && !queue.outstanding.contains(&account) {
                queue.saturation_reported = true;
                let waiting = queue.waiting.len();
                drop(queue);
                tracing::warn!(
                    event = "entitlement_lookup_queue_full",
                    ?issuer,
                    waiting,
                    in_flight = MAX_OUTSTANDING_ACCOUNTS - waiting,
                    capacity = MAX_OUTSTANDING_ACCOUNTS,
                );
            }
            return;
        }
        if !queue.outstanding.insert(account) {
            return;
        }
        queue.waiting.push_back(account);
        let waiting = queue.waiting.len();
        drop(queue);
        if waiting == 1 {
            self.wake.notify_one();
        }
        tracing::debug!(
            event = "stale_entitlement_queued",
            ?issuer,
            ?account,
            waiting
        );
    }

    pub(super) fn has_pending(&self) -> bool {
        self.pending_len() != 0
    }

    pub(super) fn outstanding(&self) -> HashSet<AccountId> {
        self.queue
            .lock()
            .expect("entitlement requests")
            .outstanding
            .clone()
    }

    pub(super) fn pending_len(&self) -> usize {
        self.queue
            .lock()
            .expect("entitlement requests")
            .waiting
            .len()
    }

    fn checkout(&self) -> LookupBatch<'_> {
        let mut queue = self.queue.lock().expect("entitlement requests");
        let count = queue.waiting.len().min(STATUS_BATCH_ENTRIES);
        let accounts = queue.waiting.drain(..count).collect();
        drop(queue);
        LookupBatch {
            requests: self,
            accounts,
        }
    }

    fn release(&self, accounts: &[AccountId]) {
        if accounts.is_empty() {
            return;
        }
        let mut queue = self.queue.lock().expect("entitlement requests");
        for account in accounts {
            queue.outstanding.remove(account);
        }
        queue.saturation_reported = false;
    }
}

#[must_use = "dropping an unfinished batch requeues its accounts"]
struct LookupBatch<'a> {
    requests: &'a Requests,
    accounts: Vec<AccountId>,
}

impl LookupBatch<'_> {
    fn retain_stale(&mut self, stale: impl Fn(AccountId) -> bool) {
        // A cached entitlement can expire during the HTTP request for other accounts.
        // Release its slot before awaiting so a later admission can request it again.
        let cached: Vec<_> = self.accounts.extract_if(.., |id| !stale(*id)).collect();
        self.requests.release(&cached);
    }

    fn complete(mut self) {
        self.requests.release(&self.accounts);
        self.accounts.clear();
    }
}

impl Drop for LookupBatch<'_> {
    fn drop(&mut self) {
        if self.accounts.is_empty() {
            return;
        }
        // Failure or cancellation keeps the reservation. Rotate behind other
        // waiters so a repeatedly failing batch cannot monopolize the reporter.
        let mut queue = self.requests.queue.lock().expect("entitlement requests");
        queue.waiting.extend(self.accounts.drain(..));
    }
}

#[must_use]
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub(super) enum LookupAction {
    Wait,
    Send,
}

#[derive(Clone, Copy, Debug)]
pub(super) struct LookupSchedule {
    due: Option<Instant>,
    allowed_at: Instant,
    backoff: Backoff,
    disabled: bool,
}

impl LookupSchedule {
    pub(super) const fn new(start: Instant, policy: BackoffPolicy) -> Self {
        Self {
            due: None,
            allowed_at: start,
            backoff: Backoff::new(policy),
            disabled: false,
        }
    }

    pub(super) const fn due(&self) -> Option<Instant> {
        self.due
    }

    pub(super) const fn is_disabled(&self) -> bool {
        self.disabled
    }

    pub(super) const fn clear_due(&mut self) {
        self.due = None;
    }

    pub(super) const fn status(&mut self, disabled: bool, now: Instant) {
        if disabled {
            self.due = None;
        } else if self.disabled {
            // Re-enrollment clears retirement backoff so stale lookups resume immediately,
            // while routine healthy heartbeats preserve endpoint-specific backoff.
            self.due = None;
            self.backoff.reset();
            self.allowed_at = now;
        }
        self.disabled = disabled;
    }

    // Reconcile the schedule directly against pending queue state so suppression
    // during backoff, disablement, or imminent Status never strands queued accounts
    // without a timer once the blocker clears.
    pub(super) fn poll(
        &mut self,
        now: Instant,
        status: Instant,
        backed_off: bool,
        has_pending: bool,
    ) -> LookupAction {
        if !has_pending || self.disabled || backed_off {
            self.due = None;
            return LookupAction::Wait;
        }
        let due = *self
            .due
            .get_or_insert_with(|| (now + DEBOUNCE).max(self.allowed_at));
        if status.saturating_duration_since(now.max(due)) <= STATUS_LEAD {
            self.due = None;
            return LookupAction::Wait;
        }
        if now < due {
            return LookupAction::Wait;
        }
        self.due = None;
        LookupAction::Send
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
    pub(super) async fn dispatch_lookup(
        &self,
        schedule: &mut LookupSchedule,
        clock: &impl ReportClock,
    ) {
        let issuer = self
            .node
            .usage
            .reporting_issuer()
            .expect("configured reporter");
        let mut batch = self.node.usage.lookups.checkout();
        // Admission can observe expiry during earlier awaits in this reporting cycle.
        let now = clock.wall_secs();
        batch.retain_stale(|account| {
            self.node.access.allowance(issuer, account, now) == Allowance::Stale
        });
        if batch.accounts.is_empty() {
            return;
        }
        let result = self.lookup(&batch.accounts).await;
        schedule.finish(clock.instant(), &result);
        if let Err(error) = result {
            tracing::warn!(
                event = "entitlement_lookup_failed",
                node = ?self.signing_key.verifying_key().to_bytes(),
                accounts = batch.accounts.len(),
                failure_class = error.class.as_str(),
                retry = !schedule.is_disabled(),
                %error,
            );
            if !schedule.is_disabled() {
                return;
            }
        }
        batch.complete();
    }

    pub(super) async fn lookup(&self, accounts: &[AccountId]) -> Result<(), AuthorityError> {
        let acked_before = self.acked_epoch.load(Ordering::Acquire);
        // Only the wire representation is canonicalized. Retries keep arrival order.
        let mut sorted = accounts.to_vec();
        sorted.sort_unstable();
        let batch = Batch {
            id: super::super::identity::random()?,
            node: self.signing_key.verifying_key().to_bytes(),
            issuer: self.authority.issuer()?,
            created_at: super::super::now().unsigned_abs(),
            body: ReportBody::EntitlementLookup { accounts: sorted },
        };
        let (generation, reply, _) = self.report(&batch).await?;
        let ReportBody::EntitlementLookup { accounts } = &batch.body else {
            unreachable!("lookup always builds ReportBody::EntitlementLookup");
        };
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
        let persisted = self
            .persist_access(
                generation,
                AccessReport::Entitlements,
                entitlements,
                acked_before,
            )
            .await?;
        tracing::debug!(event = "stale_entitlement_refreshed", node = ?batch.node, batch = ?batch.id,
            accounts = accounts.len(), refreshed = persisted.refreshed_quotas);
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
