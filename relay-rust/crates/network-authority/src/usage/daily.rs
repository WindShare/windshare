use crate::{
    Store,
    store::{load, save},
};
use anyhow::Result;
use serde::{Deserialize, Serialize};
use std::collections::BTreeMap;
use windshare_relay_access::{entitlement::DAY_SECONDS, trust::CLOCK_SKEW};

const OVERVIEW_DAYS: u64 = 7;
const WINDOW_DAYS: u64 = 30;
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
    #[serde(default = "previous_retention")]
    retained_days: u64,
    // An absent day is idle. An explicit null means a charge was committed
    // without its projection, so later charges cannot restore an exact total.
    days: BTreeMap<u64, Option<Totals>>,
}

const fn previous_retention() -> u64 {
    OVERVIEW_DAYS
}

impl Window {
    fn start(store: &impl Store, now: u64) -> Result<Self> {
        // A single cursor proves we cannot infer historical zeros. Never walk
        // the account ledger to rebuild an operator view.
        if store.scan("usage-cursor/", Some(1))?.is_empty() {
            Ok(Self {
                retained_days: WINDOW_DAYS,
                ..Self::default()
            })
        } else {
            Ok(Self::after_gap(now))
        }
    }

    fn after_gap(now: u64) -> Self {
        // A fast node may already have charged tomorrow before our UTC midnight.
        Self {
            complete_from: now.saturating_add(CLOCK_SKEW) / DAY_SECONDS + 1,
            retained_days: WINDOW_DAYS,
            ..Self::default()
        }
    }

    fn extend(&mut self, now: u64) {
        // A previously pruned seven-day window cannot prove earlier zeros.
        let retained = self.retained_days;
        if retained < WINDOW_DAYS {
            self.complete_from = self
                .complete_from
                .max((now / DAY_SECONDS).saturating_sub(retained.saturating_sub(1)));
            self.retained_days = WINDOW_DAYS;
        }
    }
}

#[cfg(any(test, target_arch = "wasm32"))]
pub fn initialize(store: &mut impl Store, now: u64) -> Result<()> {
    let mut window = match load::<Window>(store, KEY)? {
        Some(window) if window.retained_days >= WINDOW_DAYS => return Ok(()),
        Some(window) => window,
        None => Window::start(store, now)?,
    };
    window.extend(now);
    save(store, KEY, &window)?;
    tracing::info!(
        event = "relay_usage_window_started",
        complete_from = window.complete_from,
        days = WINDOW_DAYS,
    );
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

    pub(super) fn publish(&self, store: &mut impl Store) -> usize {
        self.apply(store).unwrap_or_else(|error| {
            // Preserve unaffected days and let the accounting cursor advance
            // even if the projection store is still unavailable.
            let marked = self.mark_gaps(store).is_ok();
            tracing::error!(event = "relay_usage_projection_failed", now = self.now, marked, %error);
            0
        })
    }

    fn mark_gaps(&self, store: &mut impl Store) -> Result<()> {
        if let Some(mut window) = load::<Window>(store, KEY)? {
            for &day in self.days.keys() {
                window.days.insert(day, None);
            }
            save(store, KEY, &window)?;
        }
        Ok(())
    }

    fn apply(&self, store: &mut impl Store) -> Result<usize> {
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
        window.extend(self.now);
        let oldest = oldest_day(self.now).max(window.complete_from);
        window.days.retain(|day, _| *day >= oldest);
        let mut updated = 0;
        for (&day, delta) in self.days.range(oldest..) {
            if let Some(totals) = window
                .days
                .entry(day)
                .or_insert_with(|| Some(Totals::default()))
            {
                totals.bytes = totals
                    .bytes
                    .checked_add(delta.bytes)
                    .ok_or_else(|| anyhow::anyhow!("usage bytes overflow"))?;
                totals.accounts = totals
                    .accounts
                    .checked_add(delta.accounts)
                    .ok_or_else(|| anyhow::anyhow!("usage count overflow"))?;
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
    read(store, now, OVERVIEW_DAYS)
}

#[cfg(any(test, target_arch = "wasm32"))]
pub fn history(store: &impl Store, now: u64) -> Result<Vec<DailyRelayUsage>> {
    read(store, now, WINDOW_DAYS)
}

#[cfg(any(test, target_arch = "wasm32"))]
fn read(store: &impl Store, now: u64, count: u64) -> Result<Vec<DailyRelayUsage>> {
    let mut window = load::<Window>(store, KEY)?
        .ok_or_else(|| anyhow::anyhow!("daily relay usage not initialized"))?;
    window.extend(now);
    let first = (now / DAY_SECONDS)
        .saturating_sub(count - 1)
        .max(window.complete_from);
    Ok((first..=now / DAY_SECONDS)
        .rev()
        .filter_map(|day| {
            let totals = match window.days.get(&day) {
                Some(None) => return None,
                Some(Some(totals)) => Some(totals),
                None => None,
            };
            Some(DailyRelayUsage {
                day,
                bytes: totals.map_or(0, |t| t.bytes).to_string(),
                accounts: totals.map_or(0, |t| t.accounts),
            })
        })
        .collect())
}
