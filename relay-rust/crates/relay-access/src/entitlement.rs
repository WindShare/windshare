use crate::cbor::{Decoder, Encoder};
use serde::{Deserialize, Serialize};

pub const DAY_SECONDS: u64 = 86_400;
pub const ENTITLEMENT_LIFETIME: u64 = 5 * 60;
pub const DEFAULT_DAILY_PRIORITY_SECONDS: u64 = 10 * 60;
pub const DEFAULT_DAILY_BYTES: u64 = 10 * 1024 * 1024 * 1024;

#[derive(Clone, Copy, Debug, Eq, PartialEq, Serialize, Deserialize)]
pub struct Entitlement {
    pub version: u64,
    /// UTC day number, independent of report arrival time.
    pub day: u64,
    pub valid_until: u64,
    pub remaining_bytes: u64,
    pub remaining_priority_seconds: u64,
}

#[derive(Clone, Copy, Debug, Eq, Ord, PartialEq, PartialOrd, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum Class {
    Lowest,
    Standard,
    Priority,
    Owner,
}

#[derive(Clone, Copy, Debug, Eq, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum Allowance {
    Available,
    PrioritySpent,
    Spent,
    Stale,
}

pub const fn expires_at(issued_at: u64) -> u64 {
    let lifetime = issued_at.saturating_add(ENTITLEMENT_LIFETIME);
    let midnight = (issued_at / DAY_SECONDS + 1).saturating_mul(DAY_SECONDS);
    if lifetime < midnight {
        lifetime
    } else {
        midnight
    }
}

impl Entitlement {
    pub const fn allowance(self, now: u64) -> Allowance {
        if self.day != now / DAY_SECONDS || now >= self.valid_until {
            Allowance::Stale
        } else if self.remaining_bytes == 0 {
            Allowance::Spent
        } else if self.remaining_priority_seconds == 0 {
            Allowance::PrioritySpent
        } else {
            Allowance::Available
        }
    }

    pub const fn class(allowance: Allowance) -> Class {
        match allowance {
            Allowance::Available => Class::Priority,
            Allowance::PrioritySpent => Class::Standard,
            Allowance::Spent | Allowance::Stale => Class::Lowest,
        }
    }

    pub const fn valid_snapshot(self, issued_at: u64) -> bool {
        self.version > 0
            && self.remaining_priority_seconds <= DAY_SECONDS
            && self.day == issued_at / DAY_SECONDS
            && self.valid_until > issued_at
            && self.valid_until <= expires_at(issued_at)
    }

    pub const fn supersedes(self, previous: Self) -> bool {
        if self.day != previous.day {
            return self.day > previous.day;
        }
        if self.version != previous.version {
            return self.version > previous.version;
        }
        self.valid_until > previous.valid_until
    }

    pub(crate) fn encode(self, out: &mut Encoder) {
        out.array(5);
        out.uint(self.version);
        out.uint(self.day);
        out.uint(self.valid_until);
        out.uint(self.remaining_bytes);
        out.uint(self.remaining_priority_seconds);
    }

    pub(crate) fn decode(input: &mut Decoder<'_>) -> Result<Self, crate::trust::Error> {
        input.array(5)?;
        Ok(Self {
            version: input.uint()?,
            day: input.uint()?,
            valid_until: input.uint()?,
            remaining_bytes: input.uint()?,
            remaining_priority_seconds: input.uint()?,
        })
    }
}

/// Equality is not a refresh. Snapshots advance strictly by `(day, version, valid_until)`
/// so read-only lease renewals extend `valid_until` while old tickets cannot roll back newer state.
pub fn advance(current: &mut Option<Entitlement>, next: Entitlement) -> bool {
    if current.is_some_and(|value| !next.supersedes(value)) {
        return false;
    }
    *current = Some(next);
    true
}
