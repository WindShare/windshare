use super::{Automatic, ReleaseVersion};
use serde::{Deserialize, Serialize};
use std::time::Duration;

const CHECK_INTERVAL: Duration = Duration::from_hours(24);
const RETRY_INTERVAL: Duration = Duration::from_hours(1);
// A daily refresh is often the first check that fails offline. Keep a known
// upgrade through that outage, but don't advertise a withdrawn release forever.
const UPDATE_LIFETIME: Duration = Duration::from_hours(7 * 24);

#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize, Deserialize)]
pub(super) struct Confirmation {
    checked_at: u64,
    latest: ReleaseVersion,
}

#[derive(Clone, Copy, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
pub(super) enum History {
    #[default]
    Empty,
    Success(Confirmation),
    Failed {
        attempted_at: u64,
        last_success: Option<Confirmation>,
    },
}

#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub(super) enum Status {
    #[default]
    Unknown,
    UpToDate,
    Available(ReleaseVersion),
}

impl Status {
    pub const fn available(self) -> Option<ReleaseVersion> {
        match self {
            Self::Available(version) => Some(version),
            _ => None,
        }
    }
}

pub(super) struct Review {
    pub status: Status,
    pub check_in: Duration,
    pub expires_in: Option<Duration>,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub(super) enum Wake {
    Check,
    Expire,
}

impl Review {
    // Local expiry still applies when network checks are disabled. Only arm the
    // earliest deadline so that a manual check cancels both together.
    pub fn next_wake(
        &self,
        automatic: Automatic,
        minimum_delay: Duration,
    ) -> Option<(Duration, Wake)> {
        let check = (automatic == Automatic::Enabled).then(|| self.check_in.max(minimum_delay));
        match (check, self.expires_in) {
            (Some(delay), Some(expiry)) if expiry < delay => Some((expiry, Wake::Expire)),
            (Some(delay), _) => Some((delay, Wake::Check)),
            (None, expiry) => expiry.map(|delay| (delay, Wake::Expire)),
        }
    }
}

impl History {
    pub fn recorded(self, latest: Option<ReleaseVersion>, now: u64) -> Self {
        latest.map_or_else(
            || Self::Failed {
                attempted_at: now,
                last_success: self.confirmation(now),
            },
            |latest| {
                Self::Success(Confirmation {
                    checked_at: now,
                    latest,
                })
            },
        )
    }

    fn confirmation(self, now: u64) -> Option<Confirmation> {
        let confirmed = match self {
            Self::Empty => return None,
            Self::Success(success) => success,
            Self::Failed {
                attempted_at,
                last_success,
            } => last_success
                .filter(|last| last.checked_at <= attempted_at && attempted_at <= now)?,
        };
        (remaining(confirmed.checked_at, UPDATE_LIFETIME, now) > Duration::ZERO)
            .then_some(confirmed)
    }

    pub fn review(self, current: ReleaseVersion, now: u64) -> Review {
        let check_in = match self {
            Self::Empty => Duration::ZERO,
            Self::Success(success) => remaining(success.checked_at, CHECK_INTERVAL, now),
            Self::Failed { attempted_at, .. } => remaining(attempted_at, RETRY_INTERVAL, now),
        };
        let (status, expires_in) = match self.confirmation(now) {
            Some(success) if success.latest > current => (
                Status::Available(success.latest),
                Some(remaining(success.checked_at, UPDATE_LIFETIME, now)),
            ),
            // An earlier success cannot certify that there is still no update after a failure.
            Some(_) if matches!(self, Self::Success(_)) && !check_in.is_zero() => {
                (Status::UpToDate, Some(check_in))
            }
            _ => (Status::Unknown, None),
        };
        Review {
            status,
            check_in,
            expires_in,
        }
    }
}

fn remaining(at: u64, interval: Duration, now: u64) -> Duration {
    // Clock rollback must not turn a future timestamp into an unbounded cooldown.
    now.checked_sub(at).map_or(Duration::ZERO, |age| {
        interval.saturating_sub(Duration::from_secs(age))
    })
}

#[cfg(test)]
#[path = "history_tests.rs"]
mod tests;
