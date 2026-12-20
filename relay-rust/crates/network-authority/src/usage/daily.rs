use crate::{
    Store,
    store::{load, save},
};
use anyhow::Result;
use serde::{Deserialize, Serialize};
use std::collections::BTreeMap;
use windshare_relay_access::{entitlement::DAY_SECONDS, trust::CLOCK_SKEW};

const WINDOW_DAYS: u64 = 7;
const KEY: &str = "relay-usage/daily";

const fn oldest_day(now: u64) -> u64 {
    (now / DAY_SECONDS).saturating_sub(WINDOW_DAYS - 1)
}

#[derive(Default, Deserialize, Serialize)]
struct Totals {
    // The sum of multiple valid u64 account balances can exceed u64.
    bytes: u128,
    accounts: u64,
}

#[derive(Default, Deserialize, Serialize)]
struct Window {
    complete_from: u64,
    days: BTreeMap<u64, Totals>,
}

impl Window {
    fn start(store: &impl Store, now: u64) -> Result<Self> {
        // A single cursor proves we cannot infer historical zeros. Never walk
        // the account ledger to rebuild an operator view.
        if store.scan("usage-cursor/", Some(1))?.is_empty() {
            Ok(Self::default())
        } else {
            Ok(Self::after_gap(now))
        }
    }

    fn after_gap(now: u64) -> Self {
        // A fast node may already have charged tomorrow before our UTC midnight.
        Self {
            complete_from: now.saturating_add(CLOCK_SKEW) / DAY_SECONDS + 1,
            ..Self::default()
        }
    }
}

#[cfg(any(test, target_arch = "wasm32"))]
pub fn initialize(store: &mut impl Store, now: u64) -> Result<()> {
    if !store.exists(KEY)? {
        let window = Window::start(store, now)?;
        save(store, KEY, &window)?;
        tracing::info!(
            event = "relay_usage_window_started",
            complete_from = window.complete_from
        );
    }
    Ok(())
}

pub(super) struct BatchTotals {
    now: u64,
    days: BTreeMap<u64, Totals>,
}

impl BatchTotals {
    pub(super) const fn new(now: u64) -> Self {
        Self {
            now,
            days: BTreeMap::new(),
        }
    }

    pub(super) fn record(&mut self, day: u64, previous_bytes: u64, charged: u64) {
        if charged == 0 || day < oldest_day(self.now) {
            return;
        }
        let totals = self.days.entry(day).or_default();
        totals.bytes += u128::from(charged);
        // Account-day balances are shared by every node and only ever increase.
        totals.accounts += u64::from(previous_bytes == 0);
    }

    pub(super) fn apply(self, store: &mut impl Store) -> Result<usize> {
        let Some((&latest, _)) = self.days.last_key_value() else {
            return Ok(0);
        };
        let mut window = match load::<Window>(store, KEY) {
            Ok(Some(window)) if latest < window.complete_from => return Ok(0),
            Ok(Some(window)) => window,
            Ok(None) => Window::start(store, self.now)?,
            Err(error) if error.is::<serde_json::Error>() => {
                // A malformed projection must not strand a node's accounting queue.
                tracing::error!(event = "relay_usage_window_reset", %error, now = self.now);
                Window::after_gap(self.now)
            }
            Err(error) => return Err(error),
        };
        // One row per batch, including delayed multi-day batches. Keep accepted
        // clock-skewed charges until the authority reaches their accounting day.
        let oldest = oldest_day(self.now).max(window.complete_from);
        window.days.retain(|day, _| *day >= oldest);
        let mut updated = 0;
        for (day, delta) in self.days {
            if day >= oldest {
                let totals = window.days.entry(day).or_default();
                totals.bytes += delta.bytes;
                totals.accounts += delta.accounts;
                updated += 1;
            }
        }
        save(store, KEY, &window)?;
        Ok(updated)
    }
}

#[cfg(any(test, target_arch = "wasm32"))]
#[derive(Debug, Serialize)]
pub struct DailyRelayUsage {
    pub day: u64,
    // Preserve exact byte counts past JavaScript's safe integer range.
    pub bytes: String,
    pub accounts: u64,
}

#[cfg(any(test, target_arch = "wasm32"))]
pub fn report(store: &impl Store, now: u64) -> Result<Vec<DailyRelayUsage>> {
    let window = load::<Window>(store, KEY)?
        .ok_or_else(|| anyhow::anyhow!("daily relay usage not initialized"))?;
    let first = oldest_day(now).max(window.complete_from);
    Ok((first..=now / DAY_SECONDS)
        .rev()
        .map(|day| {
            let totals = window.days.get(&day);
            DailyRelayUsage {
                day,
                bytes: totals.map_or(0, |t| t.bytes).to_string(),
                accounts: totals.map_or(0, |t| t.accounts),
            }
        })
        .collect())
}
