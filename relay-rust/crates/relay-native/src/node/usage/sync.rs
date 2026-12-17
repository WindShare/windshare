use super::backoff::{AuthorityError, Backoff, BackoffPolicy, FailureClass};
use std::time::Duration;
use tokio::sync::watch;
use windshare_relay_access::{Issuer, usage::SyncWatermarks};

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub(super) enum SyncStream {
    Blocks,
    Revocations,
}

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub(super) enum SyncTarget {
    Enrolled(u64),
    Retired,
}

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub(super) struct StatusSignal {
    pub target: SyncTarget,
    pub authority_recoveries: u64,
}

pub(super) struct SyncSignals {
    pub blocks: watch::Sender<StatusSignal>,
    pub revocations: watch::Sender<StatusSignal>,
}

impl Default for SyncSignals {
    fn default() -> Self {
        let initial = StatusSignal {
            target: SyncTarget::Retired,
            authority_recoveries: 0,
        };
        Self {
            blocks: watch::channel(initial).0,
            revocations: watch::channel(initial).0,
        }
    }
}

impl SyncSignals {
    pub(super) fn publish(&self, sync: Option<SyncWatermarks>, authority_recoveries: u64) {
        for (sender, watermark) in [
            (&self.blocks, sync.map(|s| s.block_version)),
            (&self.revocations, sync.map(|s| s.revocation_seq)),
        ] {
            sender.send_if_modified(|current| {
                let target = match (current.target, watermark) {
                    (_, None) => SyncTarget::Retired,
                    (SyncTarget::Retired, Some(next)) => SyncTarget::Enrolled(next),
                    (SyncTarget::Enrolled(previous), Some(next)) => {
                        SyncTarget::Enrolled(previous.max(next))
                    }
                };
                let next = StatusSignal {
                    target,
                    authority_recoveries,
                };
                let changed = *current != next;
                *current = next;
                changed
            });
        }
    }
}

/// One catch-up pass, ending when installed or retired. Signed pages may
/// reveal a newer target than the last heartbeat.
pub(super) struct SyncSession<'a> {
    signals: &'a mut watch::Receiver<StatusSignal>,
    target: u64,
    recovery: u64,
    failures: Backoff,
}

impl<'a> SyncSession<'a> {
    pub(super) async fn begin(
        signals: &'a mut watch::Receiver<StatusSignal>,
        installed: u64,
        policy: BackoffPolicy,
    ) -> Option<Self> {
        let signal = *signals
            .wait_for(|s| matches!(s.target, SyncTarget::Enrolled(value) if value > installed))
            .await
            .ok()?;
        signals.has_changed().ok()?;
        let SyncTarget::Enrolled(target) = signal.target else {
            return None;
        };
        Some(Self {
            signals,
            target,
            recovery: signal.authority_recoveries,
            failures: Backoff::new(policy),
        })
    }

    pub(super) fn pending(&mut self, installed: u64) -> Option<u64> {
        let latest = *self.signals.borrow_and_update();
        let SyncTarget::Enrolled(value) = latest.target else {
            return None;
        };
        self.target = self.target.max(value);
        self.recovery = latest.authority_recoveries;
        (self.target > installed && self.signals.has_changed().is_ok()).then_some(self.target)
    }

    pub(super) fn progress(&mut self, target: u64) {
        self.failures.reset();
        self.target = self.target.max(target);
    }

    pub(super) async fn retry(
        &mut self,
        stream: SyncStream,
        issuer: Issuer,
        error: AuthorityError,
    ) {
        // Retired nodes receive 403 on sync endpoints while Status marks the channel Retired.
        if error.class == FailureClass::Unauthorized
            && self.signals.borrow().target == SyncTarget::Retired
        {
            tracing::info!(
                event = "access_sync_suspended",
                ?stream,
                ?issuer,
                target = self.target,
                reason = "authority_retired_node",
            );
            self.failures.reset();
            return;
        }
        let delay = self.failures.record_failure(error.class, error.retry_after);
        tracing::warn!(event="access_sync_failed", ?stream, ?issuer, target=self.target,
            failure_class=error.class.as_str(), status=error.status, attempt=self.failures.attempts(),
            retry_in_secs=delay.as_secs(), %error);
        // Rejected (4xx) and RateLimited (429 / Retry-After) honor their own backoff window
        // rather than letting a Status recovery bypass Retry-After or storm a rejecting endpoint.
        let recoverable = matches!(
            error.class,
            FailureClass::Unauthorized | FailureClass::Transient
        );
        if self.wait(delay, recoverable).await {
            self.failures.reset();
        }
    }

    /// Ignore watermark-only updates until the original deadline. A recovery
    /// observed during the HTTP request must still count when the wait starts.
    pub(super) async fn wait(&mut self, delay: Duration, recoverable: bool) -> bool {
        let wake = self.signals.wait_for(|signal| {
            signal.target == SyncTarget::Retired
                || (recoverable && signal.authority_recoveries > self.recovery)
        });
        matches!(tokio::time::timeout(delay, wake).await, Ok(Ok(_)))
    }
}
