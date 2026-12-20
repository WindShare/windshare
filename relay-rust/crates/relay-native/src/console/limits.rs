use super::{Result, database::Management};
use rusqlite::{OptionalExtension, Transaction, params};
use std::net::IpAddr;
use windshare_relay_access::source::{bucket_ip, hmac_sha256};
use windshare_relay_console::{http::ConsoleError, text_id};

const WINDOW_MS: u64 = 60_000;

pub(super) struct Source<'a> {
    // Only operations spending a source budget require a trustworthy address. A bad
    // proxy header must not interrupt an existing session or enrollment recovery.
    pub address: Result<IpAddr, ConsoleError>,
    pub key: &'a [u8; 32],
}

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
            Self::Login => Policy {
                scope: "login",
                node: 12,
                per_source: Some(8),
            },
            // A shared office exit may legitimately enroll many devices together.
            Self::Enrollment => Policy {
                scope: "enroll",
                node: 60,
                per_source: Some(48),
            },
            Self::PasswordChange => Policy {
                scope: "password_change",
                node: 12,
                per_source: None,
            },
        }
    }
}

impl Management<'_> {
    pub(super) fn throttle(&self, operation: Operation, now: u64) -> Result<()> {
        let policy = operation.policy();
        let source = match policy.per_source {
            Some(limit) => Some((self.source.address?, limit)),
            None => None,
        };
        let (count, expires) =
            counter(&self.db, policy.scope)?.unwrap_or_else(|| (0, now.saturating_add(WINDOW_MS)));
        if count >= policy.node {
            return Err(refused(policy.scope, "node", policy.node, expires, now));
        }
        // Both counters expire together. An independently rolling source window
        // could otherwise consume two bursts in the same node window.
        if let Some((ip, limit)) = source {
            let digest = hmac_sha256(
                self.source.key,
                &[
                    policy.scope.as_bytes(),
                    &expires.to_be_bytes(),
                    bucket_ip(ip).as_bytes(),
                ],
            );
            let scope = format!("{}:{}", policy.scope, text_id(&digest));
            if counter(&self.db, &scope)?.is_some_and(|(used, _)| used >= limit) {
                return Err(refused(policy.scope, "source", limit, expires, now));
            }
            // Console rejections commit, so every limit must pass before either write.
            increment(&self.db, &scope, expires)?;
        }
        increment(&self.db, policy.scope, expires)
    }
}

fn counter(db: &Transaction<'_>, scope: &str) -> Result<Option<(u32, u64)>> {
    db.query_row(
        "SELECT attempts, expires FROM console_attempts WHERE scope=?1",
        [scope],
        |row| Ok((row.get(0)?, row.get::<_, i64>(1)?)),
    )
    .optional()?
    .map(|(count, expires)| Ok((count, u64::try_from(expires)?)))
    .transpose()
}

fn increment(db: &Transaction<'_>, scope: &str, expires: u64) -> Result<()> {
    db.execute(
        "INSERT INTO console_attempts (scope, expires, attempts) VALUES (?1, ?2, 1)
         ON CONFLICT(scope) DO UPDATE SET attempts=attempts+1",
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
