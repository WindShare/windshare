use crate::{
    Store,
    store::{load, save},
};
use anyhow::{Result, ensure};
use std::cell::Cell;

const RESERVED_THROUGH: &str = "console/fleet-observations";
// An evicted authority abandons the tail of its range. At one poll a minute
// a continuously running instance needs less than one reservation per month.
const RANGE: u64 = 65_536;
const MAX_SAFE_INTEGER: u64 = (1 << 53) - 1;

/// Only the authority's synchronous transactions order console observations.
/// Reserve ranges so neither wall-clock changes nor eviction can reorder
/// responses still in flight, without turning each poll into a database write.
#[derive(Default)]
pub struct Observations {
    last: Cell<u64>,
}

impl Observations {
    pub fn transaction<T>(&self, run: impl FnOnce() -> Result<T>) -> Result<T> {
        // A rejected commit rolls back the reservation along with its projection.
        let before = self.last.get();
        run().inspect_err(|_| self.last.set(before))
    }

    pub fn stamp(&self, store: &mut impl Store, snapshot: &mut serde_json::Value) -> Result<()> {
        let mut last = self.last.get();
        if last.is_multiple_of(RANGE) {
            last = load(store, RESERVED_THROUGH)?.unwrap_or_default();
            ensure!(
                last.is_multiple_of(RANGE) && last <= MAX_SAFE_INTEGER - RANGE,
                "invalid fleet observation range"
            );
            let through = last + RANGE;
            save(store, RESERVED_THROUGH, &through)?;
            tracing::debug!(event = "fleet_observations_reserved", after = last, through);
        }
        self.last.set(last + 1);
        snapshot["observation"] = self.last.get().into();
        Ok(())
    }
}
