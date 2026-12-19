use super::{
    super::Runtime,
    backoff::{AuthorityError, Backoff, BackoffPolicy, parse_retry_after},
    lookup::{LookupAction, LookupSchedule},
    outbox::{BatchDelivery, FlushMode},
    sync::SyncSignals,
};
use crate::storage::{AccessReport, Database, node_control::UsageCursorUpdate};
use anyhow::{Result, anyhow, ensure};
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use ed25519_dalek::SigningKey;
use serde::{Deserialize, Serialize};
use std::time::Duration;
use tokio::time::Instant;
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
const REPORT_INTERVAL: Duration = Duration::from_secs(super::REPORT_INTERVAL_SECONDS);
// Eight batches per minute under bursty contention leave 2.5 s per
// acknowledgement at this pace. An empty outbox has no polling deadline.
const HEALTHY_DRAIN_INTERVAL: Duration = Duration::from_secs(5);

/// Provides monotonic and wall-clock samples so reporting steps measure post-await
/// backoffs, cooldowns, and stale-quota checks against elapsed time instead of a
/// frozen entry timestamp.
pub(super) trait ReportClock: Sync {
    fn instant(&self) -> Instant;
    fn wall_secs(&self) -> u64;
}

#[derive(Clone, Copy, Debug, Default)]
struct SystemClock;

impl ReportClock for SystemClock {
    fn instant(&self) -> Instant {
        Instant::now()
    }

    fn wall_secs(&self) -> u64 {
        super::super::now().unsigned_abs()
    }
}

#[cfg(test)]
#[derive(Clone, Copy, Debug)]
pub(super) struct FixedClock {
    instant: Instant,
    wall_secs: u64,
}

#[cfg(test)]
impl FixedClock {
    pub(super) const fn new(instant: Instant, wall_secs: u64) -> Self {
        Self { instant, wall_secs }
    }
}

#[cfg(test)]
impl ReportClock for FixedClock {
    fn instant(&self) -> Instant {
        self.instant
    }

    fn wall_secs(&self) -> u64 {
        self.wall_secs
    }
}

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub(super) struct PersistedAccess {
    pub refreshed_quotas: usize,
    pub cursor_advanced: bool,
}

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
enum UsageOutcome {
    Idle,
    Failed,
    Delivered { wake_status: bool },
    Quarantined { wake_status: bool },
}

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
enum UsageSchedule {
    Idle,
    WaitingForCursor,
    Scheduled(Instant),
}

impl UsageSchedule {
    const fn due(self) -> Option<Instant> {
        match self {
            Self::Scheduled(at) => Some(at),
            Self::Idle | Self::WaitingForCursor => None,
        }
    }

    fn is_due_at(self, now: Instant) -> bool {
        matches!(self, Self::Scheduled(at) if now >= at)
    }
}

/// Tracks independent monotonic schedules for local persistence, status heartbeats,
/// and usage outbox retries/draining so transient or permanent failures back off
/// cleanly without stalling local durability or recovery draining.
#[derive(Clone, Copy, Debug)]
pub(super) struct ReportSchedule {
    lookup: LookupSchedule,
    next_housekeeping: Instant,
    next_status: Instant,
    usage: UsageSchedule,
    status_backoff: Backoff,
    usage_backoff: Backoff,
    authority_recoveries: u64,
    drain_interval: Duration,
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
            usage: UsageSchedule::Scheduled(start),
            status_backoff: Backoff::new(status),
            usage_backoff: Backoff::new(usage),
            authority_recoveries: 0,
            drain_interval: HEALTHY_DRAIN_INTERVAL,
        }
    }

    #[cfg(test)]
    pub(super) const fn with_drain_interval(mut self, interval: Duration) -> Self {
        self.drain_interval = interval;
        self
    }

    pub(super) fn next_deadline(&self) -> Instant {
        let mut deadline = self.next_housekeeping.min(self.next_status);
        if let Some(usage) = self.usage.due() {
            deadline = deadline.min(usage);
        }
        self.lookup.due().map_or(deadline, |at| at.min(deadline))
    }

    fn finish_usage_reply(&mut self, finished_at: Instant, has_more: bool) -> bool {
        self.usage_backoff.reset();
        self.usage = if has_more {
            UsageSchedule::Scheduled(finished_at + self.drain_interval)
        } else {
            UsageSchedule::Idle
        };
        self.status_backoff.can_retry_on_recovery()
    }

    #[cfg(test)]
    pub(super) const fn next_housekeeping(&self) -> Instant {
        self.next_housekeeping
    }

    #[cfg(test)]
    pub(super) const fn next_lookup(&self) -> Option<Instant> {
        self.lookup.due()
    }

    #[cfg(test)]
    pub(super) const fn next_usage(&self) -> Option<Instant> {
        self.usage.due()
    }

    pub(super) const fn is_waiting_for_cursor(&self) -> bool {
        matches!(self.usage, UsageSchedule::WaitingForCursor)
    }

    #[cfg(test)]
    pub(super) const fn next_status(&self) -> Instant {
        self.next_status
    }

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
    // Restored outbox rows predate this governor's in-memory debits.
    pub(super) first_local_slot: std::sync::OnceLock<i64>,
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
            first_local_slot: std::sync::OnceLock::new(),
            client,
        })
    }

    pub async fn run(&self) {
        let signals = SyncSignals::default();
        tokio::join!(
            self.run_reports(&signals),
            self.sync_blocks(signals.blocks.subscribe(), BackoffPolicy::FAST_RETRY),
            // Keep the long-lived joined future small as the independent sync loops grow.
            Box::pin(
                self.sync_revocations(signals.revocations.subscribe(), BackoffPolicy::FAST_RETRY)
            )
        );
    }

    pub(super) async fn run_reports(&self, signals: &SyncSignals) {
        let mut schedule = ReportSchedule::new(Instant::now());
        loop {
            tokio::select! {
                () = tokio::time::sleep_until(schedule.next_deadline()) => {}
                () = self.node.usage.lookups.wake.notified() => {}
            }
            self.step_reports(&mut schedule, signals, &SystemClock)
                .await;
        }
    }

    #[cfg(test)]
    pub(super) async fn run_report_cycle(&self, signals: &SyncSignals, now: u64) {
        let start = Instant::now();
        let mut schedule = ReportSchedule::new(start);
        self.step_reports(&mut schedule, signals, &FixedClock::new(start, now))
            .await;
    }

    pub(super) async fn step_reports(
        &self,
        schedule: &mut ReportSchedule,
        signals: &SyncSignals,
        clock: &impl ReportClock,
    ) {
        self.step_reports_with_bootstrap(schedule, signals, clock, async || {
            self.needs_cursor_bootstrap().await
        })
        .await;
    }

    pub(super) async fn step_reports_with_bootstrap(
        &self,
        schedule: &mut ReportSchedule,
        signals: &SyncSignals,
        clock: &impl ReportClock,
        check_bootstrap: impl AsyncFnOnce() -> Result<bool>,
    ) {
        let beat_start = clock.instant();
        let housekeeping_due = beat_start >= schedule.next_housekeeping;
        if housekeeping_due {
            schedule.next_housekeeping = beat_start + REPORT_INTERVAL;
            self.flush_due_into_schedule(schedule, clock).await;
        }

        let mut status_due = beat_start >= schedule.next_status;
        let mut bootstrapped = false;
        if status_due && resolve_cursor_bootstrap(check_bootstrap().await) {
            // A freshly initialized node database learns the authority's acknowledged
            // usage sequence via Status before stamping and submitting queued batches.
            if !self
                .attempt_status(schedule, signals, beat_start, housekeeping_due, clock)
                .await
            {
                schedule.usage_backoff.reset();
                schedule.usage = UsageSchedule::WaitingForCursor;
                self.finish_housekeeping(housekeeping_due, schedule, clock)
                    .await;
                return;
            }
            schedule.usage = UsageSchedule::Scheduled(clock.instant());
            bootstrapped = true;
            status_due = false;
        }

        // Submit the pending usage batch before querying status so fresh
        // entitlements reflect just-flushed bytes, without letting a failed
        // batch suppress policy, access, or allowance refreshes.
        let usage_outcome = if schedule.usage.is_due_at(clock.instant()) {
            self.attempt_usage(schedule, clock).await
        } else {
            UsageOutcome::Idle
        };
        let run_status = status_due
            || matches!(
                usage_outcome,
                UsageOutcome::Delivered { wake_status } if bootstrapped || wake_status
            )
            || matches!(
                usage_outcome,
                UsageOutcome::Quarantined { wake_status: true }
            );
        if run_status {
            self.attempt_status(schedule, signals, beat_start, housekeeping_due, clock)
                .await;
        }
        self.attempt_lookup(schedule, clock).await;
        self.finish_housekeeping(housekeeping_due, schedule, clock)
            .await;
    }

    async fn attempt_lookup(&self, schedule: &mut ReportSchedule, clock: &impl ReportClock) {
        let now_instant = clock.instant();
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
        // Sample wall time after draining the queue so accounts marked Stale by
        // actor admission during earlier awaits are never dropped by an older timestamp.
        let wall_now = clock.wall_secs();
        accounts.retain(|&account| {
            self.node.access.allowance(issuer, account, wall_now)
                == windshare_relay_access::entitlement::Allowance::Stale
        });
        if accounts.is_empty() {
            return;
        }
        let result = self.lookup(&accounts).await;
        let finished_at = clock.instant();
        schedule.lookup.finish(finished_at, &result);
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
            finished_at,
            schedule.next_status,
            backed_off,
            self.node.usage.lookups.has_pending(),
        );
        debug_assert_eq!(follow_up, LookupAction::Wait);
    }

    async fn flush_due_into_schedule(
        &self,
        schedule: &mut ReportSchedule,
        clock: &impl ReportClock,
    ) {
        let wall_now = clock.wall_secs();
        match self
            .flush(FlushMode::Due, wall_now, || {
                i64::try_from(clock.wall_secs()).unwrap_or(i64::MAX)
            })
            .await
        {
            Ok(true) if schedule.usage == UsageSchedule::Idle => {
                // Only wake idle usage submission; never clobber an active backoff,
                // drain timer, or cursor-bootstrap wait.
                schedule.usage = UsageSchedule::Scheduled(clock.instant());
            }
            Ok(_) => {}
            Err(error) => tracing::error!(event = "usage_persist_failed", %error),
        }
    }

    async fn finish_housekeeping(
        &self,
        housekeeping_due: bool,
        schedule: &ReportSchedule,
        clock: &impl ReportClock,
    ) {
        if !housekeeping_due {
            return;
        }
        let now = clock.wall_secs();
        // Sample only after the scheduled attempt, so an ordinary single-batch
        // report pays no extra SQL cost and a blocked cursor remains observable.
        if schedule.usage != UsageSchedule::Idle
            && tracing::enabled!(tracing::Level::INFO)
            && let Err(error) = self.log_usage_backlog(now, schedule).await
        {
            tracing::warn!(event = "usage_backlog_read_failed", %error);
        }
        if let Err(error) = self.prune_revocations(now).await {
            tracing::warn!(event = "local_revocation_prune_failed", %error);
        }
        if let Err(error) = self.prune_quotas(now).await {
            tracing::warn!(event = "access_quota_prune_failed", %error);
        }
    }

    async fn attempt_usage(
        &self,
        schedule: &mut ReportSchedule,
        clock: &impl ReportClock,
    ) -> UsageOutcome {
        match self.retry().await {
            Ok(BatchDelivery::Idle) => {
                schedule.usage_backoff.reset();
                schedule.usage = UsageSchedule::Idle;
                UsageOutcome::Idle
            }
            Ok(BatchDelivery::WaitingForCursor) => {
                schedule.usage_backoff.reset();
                schedule.usage = UsageSchedule::WaitingForCursor;
                tracing::debug!(
                    event = "usage_waiting_for_cursor",
                    node = ?self.signing_key.verifying_key().to_bytes(),
                );
                UsageOutcome::Idle
            }
            Ok(BatchDelivery::Acknowledged { has_more }) => UsageOutcome::Delivered {
                wake_status: schedule.finish_usage_reply(clock.instant(), has_more),
            },
            Ok(BatchDelivery::QuarantinedConflict { has_more }) => UsageOutcome::Quarantined {
                wake_status: schedule.finish_usage_reply(clock.instant(), has_more),
            },
            Err(error) => {
                let finished_at = clock.instant();
                let delay = schedule
                    .usage_backoff
                    .record_failure(error.class, error.retry_after);
                schedule.usage = UsageSchedule::Scheduled(finished_at + delay);
                tracing::warn!(
                    event = "authority_usage_retry",
                    failure_class = error.class.as_str(),
                    status = error.status,
                    attempt = schedule.usage_backoff.attempts(),
                    retry_in_secs = delay.as_secs(),
                    %error,
                );
                UsageOutcome::Failed
            }
        }
    }

    async fn attempt_status(
        &self,
        schedule: &mut ReportSchedule,
        signals: &SyncSignals,
        beat_start: Instant,
        housekeeping_due: bool,
        clock: &impl ReportClock,
    ) -> bool {
        self.node.usage.take_entitlement_requests();
        schedule.lookup.clear_due();
        match self.refresh().await {
            Ok(refreshed) => {
                let finished_at = clock.instant();
                schedule.lookup.status(refreshed.disabled, finished_at);
                let recovered = schedule.status_backoff.is_active();
                schedule.status_backoff.reset();
                // Keep steady-state status heartbeats phase-aligned with the 60s
                // housekeeping beat so routine HTTP latency does not drift them apart
                // and split `flush -> usage -> status` across separate wakeups.
                schedule.next_status = if recovered && !housekeeping_due {
                    finished_at + REPORT_INTERVAL
                } else {
                    (beat_start + REPORT_INTERVAL).max(finished_at)
                };
                if recovered {
                    schedule.authority_recoveries = schedule.authority_recoveries.saturating_add(1);
                }
                signals.publish(refreshed.sync, schedule.authority_recoveries);
                let wake_usage = (refreshed.cursor_advanced
                    && schedule.usage_backoff.can_retry_on_cursor_advance())
                    || (recovered && schedule.usage_backoff.can_retry_on_recovery());
                if wake_usage {
                    schedule.usage_backoff.reset();
                    schedule.usage = UsageSchedule::Scheduled(finished_at);
                } else if schedule.usage == UsageSchedule::WaitingForCursor {
                    schedule.usage = UsageSchedule::Scheduled(finished_at);
                }
                true
            }
            Err(error) => {
                let finished_at = clock.instant();
                let delay = schedule
                    .status_backoff
                    .record_failure(error.class, error.retry_after);
                schedule.next_status = finished_at + delay;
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
        let payload = serde_json::to_vec(request)?;
        if payload
            .len()
            .saturating_add(ed25519_dalek::Signature::BYTE_SIZE)
            > MAX_REPORT_BYTES
        {
            return Err(AuthorityError::rejected(anyhow!("oversized node request")));
        }
        let signed = trust::sign(domain, &payload, &self.signing_key);
        debug_assert!(signed.len() <= MAX_REPORT_BYTES);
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
        if self.node.access.generation_installed(generation) {
            return Ok(());
        }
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
    ) -> Result<PersistedAccess> {
        let store = self.store.clone();
        let node = self.node.clone();
        tokio::task::spawn_blocking(move || {
            let _writer = node.lock_control()?;
            let now = super::super::now().unsigned_abs();
            // A refresh can repeat a snapshot that's already cached from a ticket.
            // The signed cursor covers every returned balance, including unchanged rows.
            let status = match report {
                AccessReport::Status {
                    acknowledged_seq, ..
                } => Some((
                    acknowledged_seq,
                    entitlements
                        .iter()
                        .map(|entry| (entry.account, entry.entitlement.day))
                        .collect::<Vec<_>>(),
                )),
                AccessReport::Entitlements => None,
            };
            let saved = store.save_access_report(generation, report, entitlements, now)?;
            let refreshed_quotas = saved.update.quotas.len();
            if let Some((seq, balances)) = status {
                node.governor
                    .apply_status(saved.update, now, seq, balances)?;
            } else {
                node.access.apply_access_update(saved.update, now)?.log();
            }
            Ok(PersistedAccess {
                refreshed_quotas,
                cursor_advanced: saved.usage_cursor == Some(UsageCursorUpdate::Advanced),
            })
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

fn resolve_cursor_bootstrap(result: Result<bool>) -> bool {
    match result {
        Ok(needed) => needed,
        Err(error) => {
            tracing::warn!(event = "usage_cursor_check_failed", %error);
            false
        }
    }
}
