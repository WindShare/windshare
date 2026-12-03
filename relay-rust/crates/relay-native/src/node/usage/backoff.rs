use anyhow::anyhow;
use reqwest::StatusCode;
use std::{fmt, time::Duration};
use windshare_relay_access::usage::REPORT_INTERVAL_SECONDS;

/// Pacing between consecutive backlog batches once delivery is succeeding,
/// and initial transient retry delay for usage and restriction sync.
pub(super) const DRAIN_INTERVAL: Duration = Duration::from_secs(10);
pub(super) const STATUS_INTERVAL: Duration = Duration::from_secs(REPORT_INTERVAL_SECONDS);
const RATE_LIMITED_MIN_DELAY: Duration = Duration::from_secs(30);
const CLIENT_ERROR_MIN_DELAY: Duration = Duration::from_secs(REPORT_INTERVAL_SECONDS);
const TRANSIENT_MAX_BACKOFF: Duration = Duration::from_secs(5 * REPORT_INTERVAL_SECONDS);
const LONG_MAX_BACKOFF: Duration = Duration::from_secs(15 * REPORT_INTERVAL_SECONDS);
const MAX_BACKOFF_SHIFT: u32 = 16;
const JITTER_DIVISOR: u128 = 4; // Up to +25% upward jitter.
const JITTER_BASIS_POINTS: u16 = 10_000;

/// Latest authority status observation forwarded from the reporting loop to restriction sync.
#[derive(Clone, Copy, Debug, Default, Eq, PartialEq)]
pub(super) struct StatusSignal {
    /// Latest restriction version advertised by the authority (`0` when none exist or node is retired).
    pub restriction_version: u64,
    /// Incremented only when `Status` recovers from a failing state so `restriction_sync`
    /// wakes immediately after an authority outage without defeating backoff on endpoint-specific errors.
    pub authority_recoveries: u64,
}

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub(super) enum FailureClass {
    /// Network, timeout, 408, 5xx, reply verification, or local storage failure.
    Transient,
    /// HTTP 429 rate or daily quota limit.
    RateLimited,
    /// HTTP 401/403 (unregistered, retired, or invalid node signature).
    Unauthorized,
    /// Deterministic client/payload rejection (HTTP 4xx such as 400/404/413, or local pre-send
    /// request overflow) unlikely to clear on immediate retry.
    Rejected,
}

impl FailureClass {
    pub const fn as_str(self) -> &'static str {
        match self {
            Self::Transient => "transient",
            Self::RateLimited => "rate_limited",
            Self::Unauthorized => "unauthorized",
            Self::Rejected => "rejected",
        }
    }

    pub const fn classify_status(status: StatusCode) -> Self {
        match status.as_u16() {
            429 => Self::RateLimited,
            401 | 403 => Self::Unauthorized,
            408 => Self::Transient,
            400..=499 => Self::Rejected,
            _ => Self::Transient,
        }
    }
}

#[derive(Debug)]
pub(super) struct AuthorityError {
    pub class: FailureClass,
    pub status: Option<u16>,
    pub retry_after: Option<Duration>,
    pub source: anyhow::Error,
}

impl AuthorityError {
    pub fn from_status(status: StatusCode, retry_after: Option<Duration>, path: &str) -> Self {
        Self {
            class: FailureClass::classify_status(status),
            status: Some(status.as_u16()),
            retry_after,
            source: anyhow!("authority {path} returned HTTP {status}"),
        }
    }

    pub fn transient(source: impl Into<anyhow::Error>) -> Self {
        Self {
            class: FailureClass::Transient,
            status: None,
            retry_after: None,
            source: source.into(),
        }
    }

    pub fn rejected(source: impl Into<anyhow::Error>) -> Self {
        Self {
            class: FailureClass::Rejected,
            status: None,
            retry_after: None,
            source: source.into(),
        }
    }
}

impl fmt::Display for AuthorityError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        self.source.fmt(f)
    }
}

impl From<anyhow::Error> for AuthorityError {
    fn from(source: anyhow::Error) -> Self {
        Self::transient(source)
    }
}

impl From<reqwest::Error> for AuthorityError {
    fn from(source: reqwest::Error) -> Self {
        Self::transient(source)
    }
}

impl From<serde_json::Error> for AuthorityError {
    fn from(source: serde_json::Error) -> Self {
        Self::transient(source)
    }
}

impl From<tokio::task::JoinError> for AuthorityError {
    fn from(source: tokio::task::JoinError) -> Self {
        Self::transient(source)
    }
}

/// Parses an HTTP `Retry-After` header value in either delta-seconds or IMF-fixdate form.
pub(super) fn parse_retry_after(value: &str, now_secs: u64) -> Option<Duration> {
    let trimmed = value.trim();
    if let Ok(seconds) = trimmed.parse::<u64>() {
        return Some(Duration::from_secs(seconds));
    }
    let timestamp = chrono::DateTime::parse_from_rfc2822(trimmed)
        .ok()?
        .timestamp();
    let now = i64::try_from(now_secs).ok()?;
    let delta = u64::try_from(timestamp.saturating_sub(now)).unwrap_or(0);
    Some(Duration::from_secs(delta))
}

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub(super) struct BackoffPolicy {
    pub drain_interval: Duration,
    pub status_interval: Duration,
    pub transient_base: Duration,
    pub rate_limited_base: Duration,
    pub client_error_base: Duration,
    pub transient_max: Duration,
    pub long_max: Duration,
    pub jitter_enabled: bool,
}

impl BackoffPolicy {
    pub const FAST_RETRY: Self = Self {
        drain_interval: DRAIN_INTERVAL,
        status_interval: STATUS_INTERVAL,
        transient_base: DRAIN_INTERVAL,
        rate_limited_base: RATE_LIMITED_MIN_DELAY,
        client_error_base: CLIENT_ERROR_MIN_DELAY,
        transient_max: TRANSIENT_MAX_BACKOFF,
        long_max: LONG_MAX_BACKOFF,
        jitter_enabled: true,
    };

    pub const STATUS_HEARTBEAT: Self = Self {
        drain_interval: DRAIN_INTERVAL,
        status_interval: STATUS_INTERVAL,
        transient_base: STATUS_INTERVAL,
        rate_limited_base: STATUS_INTERVAL,
        client_error_base: CLIENT_ERROR_MIN_DELAY,
        transient_max: TRANSIENT_MAX_BACKOFF,
        long_max: LONG_MAX_BACKOFF,
        jitter_enabled: true,
    };

    const fn bounds(self, class: FailureClass) -> (Duration, Duration) {
        match class {
            FailureClass::Transient => (self.transient_base, self.transient_max),
            FailureClass::RateLimited => (self.rate_limited_base, self.long_max),
            FailureClass::Unauthorized | FailureClass::Rejected => {
                (self.client_error_base, self.long_max)
            }
        }
    }
}

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub(super) struct Backoff {
    policy: BackoffPolicy,
    attempts: u32,
    last_failure: Option<FailureClass>,
}

impl Backoff {
    pub const fn new(policy: BackoffPolicy) -> Self {
        Self {
            policy,
            attempts: 0,
            last_failure: None,
        }
    }

    pub const fn is_active(&self) -> bool {
        self.attempts > 0
    }

    pub const fn attempts(&self) -> u32 {
        self.attempts
    }

    pub const fn last_failure(&self) -> Option<FailureClass> {
        self.last_failure
    }

    pub const fn reset(&mut self) {
        self.attempts = 0;
        self.last_failure = None;
    }

    pub fn record_failure(
        &mut self,
        class: FailureClass,
        retry_after: Option<Duration>,
    ) -> Duration {
        let jitter_bps = if self.policy.jitter_enabled {
            random_jitter_bps()
        } else {
            0
        };
        self.record_failure_with_jitter(class, retry_after, jitter_bps)
    }

    pub fn record_failure_with_jitter(
        &mut self,
        class: FailureClass,
        retry_after: Option<Duration>,
        jitter_bps: u16,
    ) -> Duration {
        self.attempts = self.attempts.saturating_add(1);
        self.last_failure = Some(class);
        let (base, cap) = self.policy.bounds(class);
        let shift = self.attempts.saturating_sub(1).min(MAX_BACKOFF_SHIFT);
        let multiplier = 1u32 << shift;
        let exponential = base.saturating_mul(multiplier).min(cap);
        // Honor Retry-After as a floor, clamped to `cap` so an extreme header cannot wedge sync.
        let floor = retry_after.map_or(exponential, |hint| exponential.max(hint.min(cap)));
        if jitter_bps == 0 {
            return floor;
        }
        // Upward jitter (0..=25%) spreads synchronized nodes without ever firing before
        // the base delay or server-requested Retry-After.
        let max_jitter_ms = floor.as_millis() / JITTER_DIVISOR;
        let clamped_bps = u128::from(jitter_bps.min(JITTER_BASIS_POINTS));
        let jitter_ms =
            u64::try_from(max_jitter_ms * clamped_bps / u128::from(JITTER_BASIS_POINTS))
                .unwrap_or(u64::MAX);
        floor.saturating_add(Duration::from_millis(jitter_ms))
    }
}

fn random_jitter_bps() -> u16 {
    let mut bytes = [0u8; 2];
    if getrandom::fill(&mut bytes).is_err() {
        return 0;
    }
    u16::from_le_bytes(bytes) % (JITTER_BASIS_POINTS + 1)
}

#[cfg(test)]
#[path = "backoff_tests.rs"]
mod tests;
