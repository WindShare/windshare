//! Only completed socket writes enter accounting; queues and failed writes are free.
mod backoff;
mod outbox;
mod reporting;
mod restriction_sync;
#[cfg(test)]
#[path = "usage_tests.rs"]
mod tests;
pub use reporting::{Authority, Reporter};

use std::{
    collections::BTreeMap,
    sync::{Arc, Mutex, OnceLock},
};
use windshare_relay_access::{
    AccountId, Attribution, Issuer, entitlement::DAY_SECONDS, usage::REPORT_INTERVAL_SECONDS,
};

/// Micro-usage below this threshold stays coalesced in memory up to
/// `MICRO_USAGE_MAX_AGE_SECONDS` so P2P signaling and catalog browsing do not
/// trigger per-minute authority SQLite writes, while bulk relay transfers still
/// flush every report interval.
const MICRO_USAGE_FLUSH_BYTES: u64 = 1024 * 1024;
const MICRO_USAGE_MAX_AGE_SECONDS: u64 = 5 * REPORT_INTERVAL_SECONDS;

type Key = (Issuer, AccountId, u64);

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub(super) struct PendingUsage {
    pub bytes: u64,
    pub first_recorded_at: u64,
}

impl PendingUsage {
    const fn is_due(self, day: u64, now: u64) -> bool {
        self.bytes >= MICRO_USAGE_FLUSH_BYTES
            || now.saturating_sub(self.first_recorded_at) >= MICRO_USAGE_MAX_AGE_SECONDS
            || day < now / DAY_SECONDS
            || self.first_recorded_at.saturating_sub(now) >= REPORT_INTERVAL_SECONDS
    }
}

#[derive(Debug, Default, Eq, PartialEq)]
pub(super) struct DrainOutcome {
    pub ready: BTreeMap<Key, PendingUsage>,
    pub deferred_records: usize,
    pub deferred_bytes: u64,
}

#[derive(Clone, Default)]
pub struct Collector {
    issuer: Arc<OnceLock<Issuer>>,
    records: Arc<Mutex<BTreeMap<Key, PendingUsage>>>,
}
impl Collector {
    pub fn configure(&self, issuer: Issuer) {
        self.issuer.get_or_init(|| issuer);
    }

    pub fn is_configured(&self) -> bool {
        self.issuer.get().is_some()
    }

    pub fn record(&self, attribution: Attribution, bytes: usize, timestamp: u64) {
        if let Attribution::Account {
            issuer, account, ..
        } = attribution
        {
            // Self-hosted nodes only bill their reporting authority.
            if self.issuer.get() != Some(&issuer) || bytes == 0 {
                return;
            }
            let mut records = self.records.lock().expect("usage collector");
            records
                .entry((issuer, account, timestamp / DAY_SECONDS))
                .and_modify(|entry| {
                    entry.bytes = entry.bytes.saturating_add(bytes as u64);
                    entry.first_recorded_at = entry.first_recorded_at.min(timestamp);
                })
                .or_insert(PendingUsage {
                    bytes: bytes as u64,
                    first_recorded_at: timestamp,
                });
            drop(records);
        }
    }

    fn drain_all(&self) -> BTreeMap<Key, PendingUsage> {
        std::mem::take(&mut *self.records.lock().expect("usage collector"))
    }

    fn drain_due(&self, now: u64) -> DrainOutcome {
        let mut records = self.records.lock().expect("usage collector");
        let mut remaining = BTreeMap::new();
        let mut outcome = DrainOutcome::default();
        for (key, entry) in std::mem::take(&mut *records) {
            if entry.is_due(key.2, now) {
                outcome.ready.insert(key, entry);
            } else {
                outcome.deferred_records += 1;
                outcome.deferred_bytes = outcome.deferred_bytes.saturating_add(entry.bytes);
                remaining.insert(key, entry);
            }
        }
        *records = remaining;
        drop(records);
        outcome
    }

    fn restore(&self, records: BTreeMap<Key, PendingUsage>) {
        let mut pending = self.records.lock().expect("usage collector");
        for (key, restored) in records {
            pending
                .entry(key)
                .and_modify(|entry| {
                    entry.bytes = entry.bytes.saturating_add(restored.bytes);
                    entry.first_recorded_at =
                        entry.first_recorded_at.min(restored.first_recorded_at);
                })
                .or_insert(restored);
        }
        drop(pending);
    }
}

/// One writer owns this scope. The read half can flush WebSocket control frames,
/// but cannot replace the attribution of the opaque frame being written.
#[derive(Clone, Default)]
pub struct Meter(Arc<Mutex<Option<Attribution>>>);

pub struct Scope(Meter);
impl Meter {
    pub fn enter(&self, attribution: Attribution) -> Scope {
        *self.0.lock().expect("usage scope") = Some(attribution);
        Scope(self.clone())
    }

    pub(crate) fn attribution(&self) -> Option<Attribution> {
        *self.0.lock().expect("usage scope")
    }

    pub fn record(&self, collector: &Collector, bytes: usize, timestamp: u64) {
        let attribution = self.attribution();
        if let Some(attribution) = attribution {
            collector.record(attribution, bytes, timestamp);
        }
    }
}
impl Drop for Scope {
    fn drop(&mut self) {
        *self.0.0.lock().expect("usage scope") = None;
    }
}
