use super::Result;
use rusqlite::{OptionalExtension, Transaction, params};
use std::net::IpAddr;
use windshare_relay_access::source::{bucket_ip, hmac_sha256};
use windshare_relay_console::{http::ConsoleError, text_id};

const WINDOW_MS: u64 = 60_000;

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

impl Limiter<'_> {
    pub(super) fn throttle(
        &self,
        db: &Transaction<'_>,
        operation: Operation,
        now: u64,
    ) -> Result<()> {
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
        if let Some((ip, limit)) = source {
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
            // Console rejections commit, so every limit must pass before either write.
            increment(db, &scope, expires)?;
        }
        increment(db, policy.scope, expires)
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
