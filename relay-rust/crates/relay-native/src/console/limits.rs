use super::Result;
use rusqlite::{OptionalExtension, Transaction, params};
use std::{net::IpAddr, sync::Arc};
use tokio::sync::{OwnedSemaphorePermit, Semaphore};
use windshare_relay_access::source::{bucket_ip, hmac_sha256};
use windshare_relay_console::{http::ConsoleError, text_id};

const WINDOW_MS: u64 = 60_000;
// Argon2id defaults to 19 MiB per hash/verify. Separate public (2 concurrent,
// ~38 MiB) and privileged (1 concurrent, ~19 MiB) lanes keep total concurrent
// memory bounded (~57 MiB combined peak) while preventing unauthenticated
// login bursts from starving password changes or bootstrap initialization.
const MAX_CONCURRENT_PUBLIC_PASSWORD_HASHES: usize = 2;
const MAX_IN_FLIGHT_PUBLIC_PASSWORD_HASHES: usize = 6;
const MAX_CONCURRENT_PRIVILEGED_PASSWORD_HASHES: usize = 1;
const MAX_IN_FLIGHT_PRIVILEGED_PASSWORD_HASHES: usize = 2;
pub(super) const PASSWORD_BUSY_RETRY_MS: u64 = 1_000;

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(super) enum PasswordLane {
    Public,
    Privileged,
}

impl PasswordLane {
    const fn label(self) -> &'static str {
        match self {
            Self::Public => "public",
            Self::Privileged => "privileged",
        }
    }
}

struct LaneBudget {
    in_flight: Arc<Semaphore>,
    running: Arc<Semaphore>,
}

impl LaneBudget {
    fn new(running: usize, in_flight: usize) -> Self {
        debug_assert!(running > 0 && running <= in_flight);
        Self {
            in_flight: Arc::new(Semaphore::new(in_flight)),
            running: Arc::new(Semaphore::new(running)),
        }
    }

    #[cfg(test)]
    fn available_permits(&self) -> (usize, usize) {
        (
            self.running.available_permits(),
            self.in_flight.available_permits(),
        )
    }

    fn try_admit(
        &self,
        lane: PasswordLane,
        operation: &'static str,
    ) -> std::result::Result<AdmittedPasswordWork, ConsoleError> {
        let Ok(in_flight) = Arc::clone(&self.in_flight).try_acquire_owned() else {
            return Err(password_busy(lane, operation));
        };
        Ok(AdmittedPasswordWork {
            #[cfg(test)]
            lane,
            in_flight,
            running: Arc::clone(&self.running),
        })
    }
}

pub(super) struct PasswordBudget {
    public: LaneBudget,
    privileged: LaneBudget,
}

pub(super) struct AdmittedPasswordWork {
    #[cfg(test)]
    lane: PasswordLane,
    in_flight: OwnedSemaphorePermit,
    running: Arc<Semaphore>,
}

pub(super) struct PasswordHashSlot {
    in_flight: OwnedSemaphorePermit,
    running: OwnedSemaphorePermit,
}

impl PasswordBudget {
    pub(super) fn new() -> Self {
        Self::with_lane_limits(
            MAX_CONCURRENT_PUBLIC_PASSWORD_HASHES,
            MAX_IN_FLIGHT_PUBLIC_PASSWORD_HASHES,
            MAX_CONCURRENT_PRIVILEGED_PASSWORD_HASHES,
            MAX_IN_FLIGHT_PRIVILEGED_PASSWORD_HASHES,
        )
    }

    pub(super) fn with_lane_limits(
        public_running: usize,
        public_in_flight: usize,
        privileged_running: usize,
        privileged_in_flight: usize,
    ) -> Self {
        Self {
            public: LaneBudget::new(public_running, public_in_flight),
            privileged: LaneBudget::new(privileged_running, privileged_in_flight),
        }
    }

    const fn lane(&self, lane: PasswordLane) -> &LaneBudget {
        match lane {
            PasswordLane::Public => &self.public,
            PasswordLane::Privileged => &self.privileged,
        }
    }

    #[cfg(test)]
    pub(super) fn available_permits(&self, lane: PasswordLane) -> (usize, usize) {
        self.lane(lane).available_permits()
    }

    pub(super) fn try_admit(
        &self,
        lane: PasswordLane,
        operation: &'static str,
    ) -> std::result::Result<AdmittedPasswordWork, ConsoleError> {
        self.lane(lane).try_admit(lane, operation)
    }
}

impl AdmittedPasswordWork {
    pub(super) async fn acquire(self) -> PasswordHashSlot {
        let running = self
            .running
            .acquire_owned()
            .await
            .expect("password compute semaphore open");
        PasswordHashSlot {
            in_flight: self.in_flight,
            running,
        }
    }

    #[cfg(test)]
    pub(super) fn try_acquire_sync(
        self,
        operation: &'static str,
    ) -> std::result::Result<PasswordHashSlot, ConsoleError> {
        let Ok(running) = self.running.try_acquire_owned() else {
            return Err(password_busy(self.lane, operation));
        };
        Ok(PasswordHashSlot {
            in_flight: self.in_flight,
            running,
        })
    }
}

impl PasswordHashSlot {
    /// Runs memory-hard Argon2 work while holding the compute permit, then
    /// frees the compute slot before the SQLite commit transaction acquires DB locks.
    pub(super) fn run<T>(self, work: impl FnOnce() -> T) -> (T, OwnedSemaphorePermit) {
        let Self { in_flight, running } = self;
        let result = work();
        drop(running);
        (result, in_flight)
    }
}

fn password_busy(lane: PasswordLane, operation: &'static str) -> ConsoleError {
    tracing::warn!(
        event = "node_console_password_busy",
        lane = lane.label(),
        operation,
        retry_after_ms = PASSWORD_BUSY_RETRY_MS
    );
    ConsoleError::service_unavailable("server_busy", PASSWORD_BUSY_RETRY_MS)
}

/// Client address resolved by HTTP ingress for source-isolated console limits.
/// Only operations spending a source budget require a resolved address; a bad
/// proxy header must not interrupt an existing session or enrollment recovery.
#[derive(Clone, Debug)]
pub enum ClientSource {
    Resolved(IpAddr),
    InvalidProxyHeader { peer: IpAddr, reason: String },
}

#[derive(Clone, Copy)]
pub(super) struct Limiter<'a> {
    pub source: &'a ClientSource,
    pub key: &'a [u8; 32],
}

#[derive(Clone, Copy)]
pub(super) enum Operation {
    Login,
    Enrollment,
    PasswordChange,
}

struct Policy {
    scope: &'static str,
    node: u32,
    per_source: Option<u32>,
}

impl Operation {
    const fn policy(self) -> Policy {
        match self {
            // Preserve the single-source 12/min login allowance while giving the node
            // 4x headroom so a single or dual-stack caller cannot lock out the owner.
            Self::Login => Policy {
                scope: "login",
                node: 48,
                per_source: Some(12),
            },
            // Allow shared office/NAT bursts while keeping one source below half of the
            // 15-minute MAX_RECORDS pending table and leaving 4x node headroom.
            Self::Enrollment => Policy {
                scope: "enroll",
                node: 120,
                per_source: Some(30),
            },
            Self::PasswordChange => Policy {
                scope: "password_change",
                node: 12,
                per_source: None,
            },
        }
    }
}

/// Verified rate-limit reservation ready to persist once admission succeeds.
/// Separating check from commit ensures load-shed requests (`503 server_busy`)
/// never burn a caller's or node's attempt budget.
#[must_use = "commit the throttle charge once the request is admitted or charged"]
pub(super) struct ThrottleCharge {
    node_scope: &'static str,
    source_scope: Option<String>,
    expires: u64,
}

impl ThrottleCharge {
    pub(super) fn commit(self, db: &Transaction<'_>) -> Result<()> {
        if let Some(scope) = self.source_scope {
            increment(db, &scope, self.expires)?;
        }
        increment(db, self.node_scope, self.expires)
    }
}

impl Limiter<'_> {
    pub(super) fn prepare(
        &self,
        db: &Transaction<'_>,
        operation: Operation,
        now: u64,
    ) -> Result<ThrottleCharge> {
        let policy = operation.policy();
        let source = match policy.per_source {
            Some(limit) => Some((resolve_source(self.source, policy.scope)?, limit)),
            None => None,
        };
        let (count, expires) =
            counter(db, policy.scope, now)?.unwrap_or_else(|| (0, now.saturating_add(WINDOW_MS)));
        if count >= policy.node {
            return Err(refused(policy.scope, "node", policy.node, expires, now));
        }
        // Both counters expire together. An independently rolling source window
        // could otherwise consume two bursts in the same node window.
        let source_scope = if let Some((ip, limit)) = source {
            let digest = hmac_sha256(
                self.key,
                &[
                    policy.scope.as_bytes(),
                    b"\0",
                    &expires.to_be_bytes(),
                    b"\0",
                    bucket_ip(ip).as_bytes(),
                ],
            );
            let scope = format!("{}:{}", policy.scope, text_id(&digest));
            if counter(db, &scope, now)?.is_some_and(|(used, _)| used >= limit) {
                return Err(refused(policy.scope, "source", limit, expires, now));
            }
            Some(scope)
        } else {
            None
        };
        Ok(ThrottleCharge {
            node_scope: policy.scope,
            source_scope,
            expires,
        })
    }

    pub(super) fn throttle(
        &self,
        db: &Transaction<'_>,
        operation: Operation,
        now: u64,
    ) -> Result<()> {
        self.prepare(db, operation, now)?.commit(db)
    }
}

fn resolve_source(source: &ClientSource, operation: &str) -> Result<IpAddr> {
    match source {
        ClientSource::Resolved(ip) => Ok(*ip),
        ClientSource::InvalidProxyHeader { peer, reason } => {
            tracing::warn!(
                event = "node_console_source_refused",
                operation,
                %peer,
                %reason
            );
            Err(ConsoleError::bad_request("invalid_proxy_source").into())
        }
    }
}

fn counter(db: &Transaction<'_>, scope: &str, now: u64) -> Result<Option<(u32, u64)>> {
    db.query_row(
        "SELECT attempts, expires FROM console_attempts WHERE scope=?1 AND expires>?2",
        params![scope, i64::try_from(now)?],
        |row| Ok((row.get(0)?, row.get::<_, i64>(1)?)),
    )
    .optional()?
    .map(|(count, expires)| Ok((count, u64::try_from(expires)?)))
    .transpose()
}

fn increment(db: &Transaction<'_>, scope: &str, expires: u64) -> Result<()> {
    db.execute(
        "INSERT INTO console_attempts (scope, expires, attempts) VALUES (?1, ?2, 1)
         ON CONFLICT(scope) DO UPDATE SET
           attempts = CASE WHEN expires = excluded.expires THEN attempts + 1 ELSE 1 END,
           expires = excluded.expires",
        params![scope, i64::try_from(expires)?],
    )?;
    Ok(())
}

fn refused(operation: &str, scope: &str, limit: u32, expires: u64, now: u64) -> anyhow::Error {
    let retry_after_ms = expires.saturating_sub(now);
    tracing::debug!(
        event = "node_console_throttled",
        operation,
        scope,
        limit,
        expires,
        retry_after_ms
    );
    ConsoleError::too_many_requests("slow_down", retry_after_ms).into()
}

#[cfg(test)]
#[path = "limits_tests.rs"]
mod tests;
