//! The share owns the lifetime of its reverse index in the access authority.
//! Request order can differ from socket allocation order and response order.
use anyhow::{Result, anyhow};
use serde::{Deserialize, Serialize};
use std::cell::Cell;

#[derive(Default)]
pub struct Authorizations {
    in_flight: Cell<usize>,
}

#[must_use = "hold until the kernel consumes the registration decision"]
pub struct PendingAuthorization<'a>(&'a Cell<usize>);

impl Authorizations {
    pub fn begin(&self) -> PendingAuthorization<'_> {
        self.in_flight.set(self.in_flight.get() + 1);
        PendingAuthorization(&self.in_flight)
    }
}

impl Drop for PendingAuthorization<'_> {
    fn drop(&mut self) {
        self.0.set(self.0.get() - 1);
    }
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize, Deserialize)]
pub enum Index {
    Empty(i64),
    Tracked(i64),
    Overlapping(i64),
}

impl Default for Index {
    fn default() -> Self {
        // Previously persisted shares may still have a generation-zero entry.
        Self::Tracked(0)
    }
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize, Deserialize)]
pub struct Retirement {
    pub through: i64,
    pub retain: Option<[u8; 16]>,
}

impl Index {
    pub const fn is_idle(self, authorizations: &Authorizations) -> bool {
        matches!(self, Self::Empty(_)) && authorizations.in_flight.get() == 0
    }

    pub const fn generation(self) -> i64 {
        match self {
            Self::Empty(n) | Self::Tracked(n) | Self::Overlapping(n) => n,
        }
    }

    /// Persist before contacting Access. A lost response can still have created a row.
    pub fn begin(self) -> Result<Self> {
        let next = self
            .generation()
            .checked_add(1)
            .ok_or_else(|| anyhow!("registration generation exhausted"))?;
        Ok(match self {
            Self::Empty(_) => Self::Tracked(next),
            Self::Tracked(_) | Self::Overlapping(_) => Self::Overlapping(next),
        })
    }

    pub const fn retirement(
        self,
        authorizations: &Authorizations,
        owner: Option<[u8; 16]>,
    ) -> Option<Retirement> {
        // Only the kernel knows which grant won. A competing attempt may have
        // used the same credential, and an outstanding grant may still win.
        if authorizations.in_flight.get() != 0 {
            return None;
        }
        match (self, owner) {
            (Self::Empty(_), _) | (Self::Tracked(_), Some(_)) => None,
            _ => Some(Retirement {
                through: self.generation(),
                retain: owner,
            }),
        }
    }

    pub const fn acknowledged(self, delivered: Retirement) -> Self {
        if self.generation() != delivered.through {
            return self;
        }
        match delivered.retain {
            Some(_) => Self::Tracked(delivered.through),
            None => Self::Empty(delivered.through),
        }
    }
}

#[cfg(test)]
#[path = "revocation_tests.rs"]
mod tests;
