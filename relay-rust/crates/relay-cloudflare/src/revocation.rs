//! The share owns the lifetime of its reverse index in the access authority.
//! Request order can differ from socket allocation order and response order.
use anyhow::{Result, anyhow};
use serde::{Deserialize, Serialize};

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

    pub const fn retirement(self, in_flight: usize, owner: Option<[u8; 16]>) -> Option<Retirement> {
        // Only the kernel knows which grant won. A competing attempt may have
        // used the same credential, and an outstanding grant may still win.
        if in_flight != 0 {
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
