use super::{
    super::Runtime,
    backoff::{
        AuthorityError, Backoff, BackoffPolicy, FailureClass, StatusSignal, parse_retry_after,
    },
    lookup::{LookupAction, LookupSchedule},
    outbox::{BatchDelivery, FlushMode},
};
use crate::storage::{AccessReport, Database};
use anyhow::{Result, anyhow, ensure};
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use ed25519_dalek::SigningKey;
use serde::{Deserialize, Serialize};
use std::time::Duration;
use tokio::{sync::watch, time::Instant};
use windshare_relay_access::{
    Issuer,
    build::NodeBuild,
    trust,
    trust::Generation,
    usage::{
        AccountEntitlement, Batch, MAX_REPORT_BYTES, RESPONSE_DOMAIN, Reply, ReportResult,
        SignedReply, USAGE_DOMAIN,
    },
};

const HTTP_TIMEOUT: Duration = Duration::from_secs(8);

/// Tracks independent monotonic schedules for local persistence, status heartbeats,
/// and usage outbox retries/draining so transient or permanent failures back off
/// cleanly without stalling local durability or recovery draining.
#[derive(Clone, Copy, Debug)]
pub(super) struct ReportSchedule {
    lookup: LookupSchedule,
    next_housekeeping: Instant,
    next_status: Instant,
    next_usage: Option<Instant>,
    status_backoff: Backoff,
    usage_backoff: Backoff,
    last_acknowledged_seq: Option<u64>,
    authority_recoveries: u64,
    usage_waiting_for_cursor: bool,
    drain_interval: Duration,
    status_interval: Duration,
}

impl ReportSchedule {
    pub(super) const fn new(start: Instant) -> Self {
        Self::with_policies(
            start,
            BackoffPolicy::FAST_RETRY,
            BackoffPolicy::STATUS_HEARTBEAT,
        )
    }

    pub(super) const fn with_policies(
        start: Instant,
        usage: BackoffPolicy,
        status: BackoffPolicy,
    ) -> Self {
        Self {
            lookup: LookupSchedule::new(start, usage),
            next_housekeeping: start,
            next_status: start,
            next_usage: Some(start),
            status_backoff: Backoff::new(status),
            usage_backoff: Backoff::new(usage),
            last_acknowledged_seq: None,
            authority_recoveries: 0,
            usage_waiting_for_cursor: false,
            drain_interval: usage.drain_interval,
            status_interval: status.status_interval,
        }
    }

    pub(super) fn next_deadline(&self) -> Instant {
        let mut deadline = self.next_housekeeping.min(self.next_status);
        if let Some(usage) = self.next_usage {
            deadline = deadline.min(usage);
        }
        self.lookup.due().map_or(deadline, |at| at.min(deadline))
    }

    #[cfg(test)]
    pub(super) const fn next_lookup(&self) -> Option<Instant> {
        self.lookup.due()
    }

    #[cfg(test)]
    pub(super) const fn next_usage(&self) -> Option<Instant> {
        self.next_usage
    }

    #[cfg(test)]
    pub(super) const fn next_status(&self) -> Instant {
        self.next_status
    }

    #[cfg(test)]
    pub(super) const fn usage_attempts(&self) -> u32 {
        self.usage_backoff.attempts()
    }

    #[cfg(test)]
    pub(super) const fn status_attempts(&self) -> u32 {
        self.status_backoff.attempts()
    }
}

#[derive(Clone, Debug, Eq, PartialEq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Authority {
    pub url: String,
    pub issuer: String,
}
impl Authority {
    pub fn issuer(&self) -> Result<Issuer> {
        URL_SAFE_NO_PAD
            .decode(&self.issuer)?
            .try_into()
            .map_err(|_| anyhow!("authority issuer width"))
    }
    pub fn validate(&self) -> Result<()> {
        self.issuer()?;
        ensure!(
            self.url
                .trim_matches(|c: char| c.is_whitespace() || c == '\u{feff}')
                == self.url
                && !self.url.bytes().any(|byte| byte.is_ascii_control())
                && !self.url.contains(['?', '#', '\\', '@']),
            "authority must use its public API host"
        );
        let url = url::Url::parse(&self.url)?;
        let loopback = match url.host() {
            Some(url::Host::Domain("localhost")) => true,
            Some(url::Host::Ipv4(ip)) => ip.is_loopback(),
            Some(url::Host::Ipv6(ip)) => ip.is_loopback(),
            _ => false,
        };
        ensure!(
            url.scheme() == "https" || url.scheme() == "http" && loopback,
            "authority requires HTTPS"
        );
        ensure!(
            url.username().is_empty()
                && url.password().is_none()
                && url.query().is_none()
                && url.fragment().is_none()
                && url.port() != Some(0)
                && url.path() == "/"
                && self.url.split_once("://").is_some_and(|(_, rest)| {
                    rest.split_once('/').is_none_or(|(_, path)| path.is_empty())
                })
                && !url
                    .host_str()
                    .is_some_and(|host| host.ends_with(".workers.dev")),
            "authority must use its public API host"
        );
        Ok(())
    }
}

pub struct Reporter {
    pub(super) node: Runtime,
    pub(super) store: Database,
    pub(super) signing_key: SigningKey,
    pub(super) authority: Authority,
    pub(super) build: Option<NodeBuild>,
    client: reqwest::Client,
}
impl Reporter {
    pub fn new(
        node: Runtime,
        store: Database,
        signing_key: SigningKey,
        authority: Authority,
        build: Option<NodeBuild>,
    ) -> Result<Self> {
        authority.validate()?;
        let client = reqwest::Client::builder()
            .timeout(HTTP_TIMEOUT)
            .redirect(reqwest::redirect::Policy::none())
            .build()?;
        node.usage.configure(authority.issuer()?);
        Ok(Self {
            node,
            store,
            signing_key,
            authority,
            build,
            client,
        })
    }

    pub async fn run(&self) {
        let (signals, updates) = watch::channel(StatusSignal::default());
        tokio::join!(
            self.run_reports(&signals),
            self.sync_restrictions(updates, BackoffPolicy::FAST_RETRY)
        );
    }

    pub(super) async fn run_reports(&self, signals: &watch::Sender<StatusSignal>) {
        let mut schedule = ReportSchedule::new(Instant::now());
        loop {
            tokio::select! {
                () = tokio::time::sleep_until(schedule.next_deadline()) => {}
                () = self.node.usage.lookups.wake.notified() => {}
            }
            let now_instant = Instant::now();
            let wall_now = super::super::now().unsigned_abs();
            self.step_reports(&mut schedule, signals, now_instant, wall_now)
                .await;
        }
    }

    #[cfg(test)]
    pub(super) async fn run_report_cycle(&self, signals: &watch::Sender<StatusSignal>, now: u64) {
        let start = Instant::now();
        let mut schedule = ReportSchedule::new(start);
        self.step_reports(&mut schedule, signals, start, now).await;
    }

    pub(super) async fn step_reports(
        &self,
        schedule: &mut ReportSchedule,
        signals: &watch::Sender<StatusSignal>,
        now_instant: Instant,
        wall_now: u64,
    ) {
        let housekeeping_due = now_instant >= schedule.next_housekeeping;
        if housekeeping_due {
            schedule.next_housekeeping = now_instant + schedule.status_interval;
            self.flush_due_into_schedule(schedule, now_instant, wall_now)
                .await;
        }

        let mut status_due = now_instant >= schedule.next_status;
        let mut bootstrapped = false;
        if status_due && self.should_bootstrap_cursor().await {
            // A freshly initialized node database learns the authority's acknowledged
            // usage sequence via Status before stamping and submitting queued batches.
            if !self.attempt_status(schedule, signals, now_instant).await {
                schedule.next_usage = None;
                schedule.usage_waiting_for_cursor = true;
                self.finish_housekeeping(housekeeping_due, wall_now).await;
                return;
            }
            schedule.next_usage = Some(now_instant);
            bootstrapped = true;
            status_due = false;
        }

        // Submit the pending usage batch before querying status so fresh
        // entitlements reflect just-flushed bytes, without letting a failed
        // batch suppress policy, restriction, or allowance refreshes.
        let usage_delivered = if schedule.next_usage.is_some_and(|at| now_instant >= at) {
            self.attempt_usage(schedule, now_instant).await
        } else {
            false
        };
        if status_due || (bootstrapped && usage_delivered) || now_instant >= schedule.next_status {
            self.attempt_status(schedule, signals, now_instant).await;
        }
        self.attempt_lookup(schedule, now_instant, wall_now).await;
        self.finish_housekeeping(housekeeping_due, wall_now).await;
    }

    async fn attempt_lookup(
        &self,
        schedule: &mut ReportSchedule,
        now_instant: Instant,
        wall_now: u64,
    ) {
        let backed_off = schedule.status_backoff.is_active() || schedule.usage_backoff.is_active();
        if schedule.lookup.poll(
            now_instant,
            schedule.next_status,
            backed_off,
            self.node.usage.lookups.has_pending(),
        ) == LookupAction::Wait
        {
            return;
        }
        let issuer = self
            .node
            .usage
            .reporting_issuer()
            .expect("configured reporter");
        let mut accounts = self.node.usage.take_entitlement_requests();
        accounts.retain(|&account| {
            self.node.access.allowance(issuer, account, wall_now)
                == windshare_relay_access::entitlement::Allowance::Stale
        });
        if accounts.is_empty() {
            return;
        }
        let result = self.lookup(&accounts).await;
        schedule.lookup.finish(now_instant, &result);
        if let Err(error) = result {
            tracing::warn!(
                event = "entitlement_lookup_failed",
                node = ?self.signing_key.verifying_key().to_bytes(),
                accounts = accounts.len(),
                failure_class = error.class.as_str(),
                %error,
            );
            if !schedule.lookup.is_disabled() {
                self.node.usage.lookups.restore(accounts);
            }
        }
        // Re-arm immediately when a retry was restored or new requests arrived in flight.
        let follow_up = schedule.lookup.poll(
            now_instant,
            schedule.next_status,
            backed_off,
            self.node.usage.lookups.has_pending(),
        );
        debug_assert_eq!(follow_up, LookupAction::Wait);
    }

    async fn flush_due_into_schedule(
        &self,
        schedule: &mut ReportSchedule,
        now_instant: Instant,
        wall_now: u64,
    ) {
        match self
            .flush(FlushMode::Due, wall_now, super::super::now)
            .await
        {
            Ok(true) if schedule.next_usage.is_none() => {
                // Only wake idle usage submission; never clobber an active backoff or drain timer.
                schedule.next_usage = Some(now_instant);
            }
            Ok(_) => {}
            Err(error) => tracing::error!(event = "usage_persist_failed", %error),
        }
    }

    async fn should_bootstrap_cursor(&self) -> bool {
        match self.needs_cursor_bootstrap().await {
            Ok(needed) => needed,
            Err(error) => {
                tracing::warn!(event = "usage_cursor_check_failed", %error);
                false
            }
        }
    }

    async fn finish_housekeeping(&self, housekeeping_due: bool, wall_now: u64) {
        if housekeeping_due && let Err(error) = self.prune_quotas(wall_now).await {
            tracing::warn!(event = "access_quota_prune_failed", %error);
        }
    }

    async fn attempt_usage(&self, schedule: &mut ReportSchedule, now_instant: Instant) -> bool {
        match self.retry().await {
            Ok(BatchDelivery::Idle) => {
                schedule.usage_backoff.reset();
                schedule.next_usage = None;
                false
            }
            Ok(BatchDelivery::Acknowledged { has_more }) => {
                schedule.usage_backoff.reset();
                schedule.next_usage = has_more.then(|| now_instant + schedule.drain_interval);
                // Reaching the authority proves connectivity/auth recovered, so wake a
                // backed-off status heartbeat promptly unless status failed with 4xx rejection.
                if schedule.status_backoff.is_active()
                    && schedule.status_backoff.last_failure() != Some(FailureClass::Rejected)
                {
                    schedule.next_status = now_instant;
                }
                true
            }
            Err(error) => {
                let delay = schedule
                    .usage_backoff
                    .record_failure(error.class, error.retry_after);
                schedule.next_usage = Some(now_instant + delay);
                tracing::warn!(
                    event = "authority_usage_retry",
                    failure_class = error.class.as_str(),
                    status = error.status,
                    attempt = schedule.usage_backoff.attempts(),
                    retry_in_secs = delay.as_secs(),
                    %error,
                );
                false
            }
        }
    }

    async fn attempt_status(
        &self,
        schedule: &mut ReportSchedule,
        signals: &watch::Sender<StatusSignal>,
        now_instant: Instant,
    ) -> bool {
        self.node.usage.take_entitlement_requests();
        schedule.lookup.clear_due();
        match self.refresh().await {
            Ok(refreshed) => {
                schedule.lookup.status(refreshed.disabled, now_instant);
                let recovered = schedule.status_backoff.is_active();
                schedule.status_backoff.reset();
                schedule.next_status = now_instant + schedule.status_interval;
                let cursor_advanced = schedule
                    .last_acknowledged_seq
                    .is_some_and(|prev| refreshed.acknowledged_seq > prev);
                schedule.last_acknowledged_seq = Some(refreshed.acknowledged_seq);
                if recovered {
                    schedule.authority_recoveries = schedule.authority_recoveries.saturating_add(1);
                }
                let next_recoveries = schedule.authority_recoveries;
                signals.send_if_modified(|current| {
                    let version_changed = refreshed.restriction_version
                        > current.restriction_version
                        || (refreshed.restriction_version == 0 && current.restriction_version != 0);
                    let recovery_changed = next_recoveries > current.authority_recoveries;
                    if !version_changed && !recovery_changed {
                        return false;
                    }
                    if version_changed {
                        current.restriction_version = refreshed.restriction_version;
                    }
                    if recovery_changed {
                        current.authority_recoveries = next_recoveries;
                    }
                    true
                });
                // Reset usage backoff only on a real outage recovery (not routine healthy
                // heartbeats, which must not defeat backoff on usage-only failures) or when
                // the authority cursor advanced (which can unblock stale sequence rejections).
                let wake_usage = schedule.usage_backoff.is_active()
                    && (cursor_advanced
                        || (recovered
                            && schedule.usage_backoff.last_failure()
                                != Some(FailureClass::Rejected)));
                if wake_usage {
                    schedule.usage_backoff.reset();
                    schedule.next_usage = Some(now_instant);
                } else if schedule.usage_waiting_for_cursor {
                    schedule.usage_waiting_for_cursor = false;
                    if schedule.next_usage.is_none() {
                        schedule.next_usage = Some(now_instant);
                    }
                }
                true
            }
            Err(error) => {
                let delay = schedule
                    .status_backoff
                    .record_failure(error.class, error.retry_after);
                schedule.next_status = now_instant + delay;
                tracing::warn!(
                    event = "authority_status_retry",
                    failure_class = error.class.as_str(),
                    status = error.status,
                    attempt = schedule.status_backoff.attempts(),
                    retry_in_secs = delay.as_secs(),
                    %error,
                );
                false
            }
        }
    }

    pub(super) async fn report(
        &self,
        batch: &Batch,
    ) -> Result<(Generation, Reply<ReportResult>, bool), AuthorityError> {
        let (signed, login) = self.post("/v1/node/usage", USAGE_DOMAIN, batch).await?;
        let (generation, reply) = self.node.access.verify_reply(
            signed,
            batch.issuer,
            batch.node,
            batch.id,
            super::super::now().unsigned_abs(),
            RESPONSE_DOMAIN,
        )?;
        Ok((generation, reply, login))
    }

    pub(super) async fn post(
        &self,
        path: &str,
        domain: &[u8],
        request: &(impl Serialize + Sync),
    ) -> Result<(SignedReply, bool), AuthorityError> {
        let signed = trust::sign(domain, &serde_json::to_vec(request)?, &self.signing_key);
        if signed.len() > MAX_REPORT_BYTES {
            return Err(AuthorityError::transient(anyhow!("oversized node request")));
        }
        let mut response = self
            .client
            .post(format!(
                "{}{path}",
                self.authority.url.trim_end_matches('/')
            ))
            .header("content-type", "application/octet-stream")
            .body(signed)
            .send()
            .await?;
        let status = response.status();
        if !status.is_success() {
            let retry_after = response
                .headers()
                .get(reqwest::header::RETRY_AFTER)
                .and_then(|value| value.to_str().ok())
                .and_then(|value| parse_retry_after(value, super::super::now().unsigned_abs()));
            return Err(AuthorityError::from_status(status, retry_after, path));
        }
        let login = response
            .headers()
            .get(windshare_relay_access::device_login::CAPABILITY_HEADER)
            .is_some_and(|header| {
                header == windshare_relay_access::device_login::CAPABILITY_VERSION
            });
        let mut bytes = Vec::new();
        while let Some(chunk) = response.chunk().await? {
            if bytes.len() + chunk.len() > MAX_REPORT_BYTES {
                return Err(AuthorityError::transient(anyhow!(
                    "oversized authority response"
                )));
            }
            bytes.extend_from_slice(&chunk);
        }
        Ok((serde_json::from_slice(&bytes)?, login))
    }

    pub(super) async fn persist_generation(&self, generation: Generation) -> Result<()> {
        let store = self.store.clone();
        let node = self.node.clone();
        tokio::task::spawn_blocking(move || {
            let writer = node.lock_control()?;
            // Persist the generation rollback barrier before the reply takes effect.
            let authority = store.save_authority(generation)?;
            let result = node.access.apply_authority(authority);
            drop(writer);
            result
        })
        .await?
    }

    pub(super) async fn persist_access(
        &self,
        generation: Generation,
        report: AccessReport,
        entitlements: Vec<AccountEntitlement>,
    ) -> Result<usize> {
        let store = self.store.clone();
        let node = self.node.clone();
        tokio::task::spawn_blocking(move || {
            let _writer = node.lock_control()?;
            let now = super::super::now().unsigned_abs();
            let update = store.save_access_report(generation, report, entitlements, now)?;
            let refreshed = update.quotas.len();
            node.access.apply_access_update(update, now)?;
            Ok(refreshed)
        })
        .await?
    }

    async fn prune_quotas(&self, now: u64) -> Result<()> {
        let store = self.store.clone();
        tokio::task::spawn_blocking(move || store.prune_quotas(now)).await??;
        Ok(())
    }

    pub async fn shutdown(&self) -> Result<()> {
        let now = super::super::now().unsigned_abs();
        self.flush(FlushMode::All, now, super::super::now)
            .await
            .map(|_| ())
    }
}
