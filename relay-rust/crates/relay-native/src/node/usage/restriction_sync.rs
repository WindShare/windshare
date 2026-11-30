use super::{
    Reporter,
    backoff::{AuthorityError, Backoff, BackoffPolicy, FailureClass, StatusSignal},
};
use anyhow::{Result, anyhow};
use std::time::Duration;
use tokio::sync::watch;
use windshare_relay_access::{
    Issuer,
    restrictions::{self, PAGE_ENTRIES, PageRequest, PageResult, Restriction, Restrictions},
    trust::Generation,
};

enum SyncOutcome {
    Installed,
    Superseded(u64),
    Cancelled,
    Shutdown,
}

enum PageStep {
    Fetched(Generation, PageResult),
    Superseded(u64),
    Cancelled,
    Shutdown,
}

enum WaitOutcome {
    Retry,
    Recovered,
    Superseded(u64),
    Cancelled,
    Shutdown,
}

impl Reporter {
    pub(super) async fn sync_restrictions(
        &self,
        mut signals: watch::Receiver<StatusSignal>,
        policy: BackoffPolicy,
    ) {
        let issuer = self.authority.issuer().expect("validated authority issuer");
        let mut target = self.node.access.restriction_version(issuer);
        let mut backoff = Backoff::new(policy);
        let mut last_recovery = signals.borrow().authority_recoveries;
        loop {
            let installed = self.node.access.restriction_version(issuer);
            if target <= installed {
                let Ok(signal) = signals
                    .wait_for(|signal| signal.restriction_version > installed)
                    .await
                else {
                    return;
                };
                target = signal.restriction_version;
                last_recovery = signal.authority_recoveries;
                backoff.reset();
            }
            let latest = *signals.borrow_and_update();
            last_recovery = last_recovery.max(latest.authority_recoveries);
            if latest.restriction_version == 0 {
                backoff.reset();
                target = installed;
                continue;
            }
            target = target.max(latest.restriction_version);
            match self
                .sync_version(
                    issuer,
                    target,
                    &mut signals,
                    &mut backoff,
                    &mut last_recovery,
                )
                .await
            {
                Ok(SyncOutcome::Installed) => backoff.reset(),
                Ok(SyncOutcome::Superseded(current)) => {
                    backoff.reset();
                    target = current;
                }
                Ok(SyncOutcome::Cancelled) => {
                    backoff.reset();
                    target = self.node.access.restriction_version(issuer);
                }
                Ok(SyncOutcome::Shutdown) => return,
                Err(error) => {
                    if !self
                        .handle_sync_error(
                            issuer,
                            &error,
                            &mut target,
                            &mut signals,
                            &mut backoff,
                            &mut last_recovery,
                        )
                        .await
                    {
                        return;
                    }
                }
            }
        }
    }

    async fn handle_sync_error(
        &self,
        issuer: Issuer,
        error: &AuthorityError,
        target: &mut u64,
        signals: &mut watch::Receiver<StatusSignal>,
        backoff: &mut Backoff,
        last_recovery: &mut u64,
    ) -> bool {
        // Retired nodes receive 403 on `/v1/node/restrictions` and restriction_version=0 on Status;
        // once retirement is observed, stop polling until the node is re-enrolled.
        if error.class == FailureClass::Unauthorized && signals.borrow().restriction_version == 0 {
            tracing::info!(
                event = "restriction_sync_suspended",
                ?issuer,
                version = *target,
                reason = "authority_retired_node",
            );
            backoff.reset();
            *target = self.node.access.restriction_version(issuer);
            return true;
        }
        let delay = backoff.record_failure(error.class, error.retry_after);
        tracing::warn!(
            event = "restriction_sync_failed",
            ?issuer,
            version = *target,
            failure_class = error.class.as_str(),
            status = error.status,
            attempt = backoff.attempts(),
            retry_in_secs = delay.as_secs(),
            %error,
        );
        let wake_on_recovery = error.class != FailureClass::Rejected;
        match wait_for_retry(signals, delay, *target, last_recovery, wake_on_recovery).await {
            WaitOutcome::Retry => true,
            WaitOutcome::Recovered => {
                backoff.reset();
                true
            }
            WaitOutcome::Superseded(current) => {
                backoff.reset();
                *target = current;
                true
            }
            WaitOutcome::Cancelled => {
                backoff.reset();
                *target = self.node.access.restriction_version(issuer);
                true
            }
            WaitOutcome::Shutdown => false,
        }
    }

    async fn sync_version(
        &self,
        issuer: Issuer,
        version: u64,
        signals: &mut watch::Receiver<StatusSignal>,
        backoff: &mut Backoff,
        last_recovery: &mut u64,
    ) -> Result<SyncOutcome, AuthorityError> {
        let mut snapshot = Restrictions {
            version,
            ..Restrictions::default()
        };
        let mut after = None;
        loop {
            let (generation, result) = match self
                .retry_page(issuer, version, after, signals, backoff, last_recovery)
                .await?
            {
                PageStep::Fetched(generation, result) => (generation, result),
                PageStep::Superseded(current) => return Ok(SyncOutcome::Superseded(current)),
                PageStep::Cancelled => return Ok(SyncOutcome::Cancelled),
                PageStep::Shutdown => return Ok(SyncOutcome::Shutdown),
            };
            match result {
                PageResult::Superseded { version: current } => {
                    if current <= version {
                        return Err(AuthorityError::transient(anyhow!(
                            "authority restriction version rollback"
                        )));
                    }
                    return Ok(SyncOutcome::Superseded(current));
                }
                PageResult::Page { entries, more } => {
                    if !(entries.len() <= PAGE_ENTRIES && (!more || entries.len() == PAGE_ENTRIES))
                    {
                        return Err(AuthorityError::transient(anyhow!(
                            "invalid authority restriction page"
                        )));
                    }
                    after = entries.last().copied();
                    for entry in entries {
                        if !snapshot.insert(entry) {
                            return Err(AuthorityError::transient(anyhow!(
                                "duplicate authority restriction"
                            )));
                        }
                    }
                    if !more {
                        self.install_restrictions(issuer, generation, snapshot)
                            .await?;
                        return Ok(SyncOutcome::Installed);
                    }
                }
            }
        }
    }

    async fn retry_page(
        &self,
        issuer: Issuer,
        version: u64,
        after: Option<Restriction>,
        signals: &mut watch::Receiver<StatusSignal>,
        backoff: &mut Backoff,
        last_recovery: &mut u64,
    ) -> Result<PageStep, AuthorityError> {
        loop {
            match self.restriction_page(issuer, version, after).await {
                Ok((generation, page)) => {
                    backoff.reset();
                    return Ok(PageStep::Fetched(generation, page));
                }
                Err(error)
                    if matches!(
                        error.class,
                        FailureClass::Unauthorized | FailureClass::Rejected
                    ) =>
                {
                    // Break out of pagination on 4xx rejections so retired or unauthorized
                    // nodes cannot spin indefinitely inside an in-flight snapshot fetch.
                    return Err(error);
                }
                Err(error) => {
                    let delay = backoff.record_failure(error.class, error.retry_after);
                    tracing::warn!(
                        event = "restriction_page_retry",
                        ?issuer,
                        version,
                        ?after,
                        failure_class = error.class.as_str(),
                        status = error.status,
                        attempt = backoff.attempts(),
                        retry_in_secs = delay.as_secs(),
                        %error,
                    );
                    match wait_for_retry(signals, delay, version, last_recovery, true).await {
                        WaitOutcome::Retry => {}
                        WaitOutcome::Recovered => backoff.reset(),
                        WaitOutcome::Superseded(current) => {
                            return Ok(PageStep::Superseded(current));
                        }
                        WaitOutcome::Cancelled => return Ok(PageStep::Cancelled),
                        WaitOutcome::Shutdown => return Ok(PageStep::Shutdown),
                    }
                }
            }
        }
    }

    async fn restriction_page(
        &self,
        issuer: Issuer,
        version: u64,
        after: Option<Restriction>,
    ) -> Result<(Generation, PageResult), AuthorityError> {
        let request = PageRequest {
            id: super::super::identity::random()?,
            issuer,
            node: self.signing_key.verifying_key().to_bytes(),
            version,
            after,
        };
        let (signed, _) = self
            .post(
                "/v1/node/restrictions",
                restrictions::REQUEST_DOMAIN,
                &request,
            )
            .await?;
        let (generation, reply) = self.node.access.verify_reply(
            signed,
            issuer,
            request.node,
            request.id,
            super::super::now().unsigned_abs(),
            restrictions::RESPONSE_DOMAIN,
        )?;
        Ok((generation, reply.result))
    }

    async fn install_restrictions(
        &self,
        issuer: Issuer,
        generation: Generation,
        snapshot: Restrictions,
    ) -> Result<()> {
        self.persist_generation(generation).await?;
        let store = self.store.clone();
        let snapshot = tokio::task::spawn_blocking(move || {
            store.save_restrictions(issuer, &snapshot)?;
            Ok::<_, anyhow::Error>(snapshot)
        })
        .await??;
        self.node.access.restrict(issuer, snapshot);
        Ok(())
    }
}

async fn wait_for_retry(
    signals: &mut watch::Receiver<StatusSignal>,
    delay: Duration,
    target: u64,
    last_recovery: &mut u64,
    wake_on_recovery: bool,
) -> WaitOutcome {
    let sleep = tokio::time::sleep(delay);
    tokio::pin!(sleep);
    loop {
        tokio::select! {
            () = &mut sleep => return WaitOutcome::Retry,
            changed = signals.changed() => {
                if changed.is_err() {
                    return WaitOutcome::Shutdown;
                }
                let signal = *signals.borrow_and_update();
                let recovered = signal.authority_recoveries > *last_recovery;
                *last_recovery = signal.authority_recoveries;
                if signal.restriction_version == 0 {
                    return WaitOutcome::Cancelled;
                }
                if signal.restriction_version > target {
                    return WaitOutcome::Superseded(signal.restriction_version);
                }
                if wake_on_recovery && recovered {
                    return WaitOutcome::Recovered;
                }
            }
        }
    }
}
