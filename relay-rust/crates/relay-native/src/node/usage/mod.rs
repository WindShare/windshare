//! Completed socket writes and governor contention are independent usage measurements.
mod backoff;
mod block_sync;
mod lookup;
mod outbox;
mod reporting;
mod revocation_sync;
mod sync;
#[cfg(test)]
#[path = "usage_tests.rs"]
mod tests;
pub use reporting::{Authority, Reporter};

use std::{
    collections::BTreeMap,
    sync::{
        Arc, Mutex, OnceLock,
        atomic::{AtomicU64, Ordering},
    },
};
use windshare_relay_access::{
    AccountId, Attribution, Issuer,
    entitlement::DAY_SECONDS,
    usage::{
        DAY_MILLIS, DayIntervalMs, MILLIS_PER_SECOND, REPORT_INTERVAL_SECONDS, canonicalize, union,
    },
};

/// Micro-usage below this threshold stays coalesced in memory up to
/// `MICRO_USAGE_MAX_AGE_SECONDS` so P2P signaling and catalog browsing do not
/// trigger per-minute authority SQLite writes, while bulk relay transfers still
/// flush every report interval.
const MICRO_USAGE_FLUSH_BYTES: u64 = 1024 * 1024;
const MICRO_USAGE_MAX_AGE_SECONDS: u64 = 5 * REPORT_INTERVAL_SECONDS;

type Key = (Issuer, AccountId, u64);

#[derive(Clone, Copy, Debug, Eq, Ord, PartialEq, PartialOrd)]
pub(super) struct PrioritySpan {
    pub account: AccountId,
    pub start_ms: u64,
    pub end_ms: u64,
}

impl PrioritySpan {
    // A grant can qualify across midnight. Reservation and reporting must
    // partition that exact span identically, even after a wall-clock step.
    pub(super) fn intervals(mut self) -> impl Iterator<Item = (u64, DayIntervalMs)> {
        std::iter::from_fn(move || {
            if self.start_ms >= self.end_ms {
                return None;
            }
            let day = self.start_ms / DAY_MILLIS;
            let offset = day * DAY_MILLIS;
            let end = self.end_ms.min(offset.saturating_add(DAY_MILLIS));
            let interval = DayIntervalMs(
                u32::try_from(self.start_ms - offset).expect("UTC millisecond"),
                u32::try_from(end - offset).expect("UTC millisecond"),
            );
            self.start_ms = end;
            Some((day, interval))
        })
    }

    pub(super) fn append(self, spans: &mut Vec<Self>) {
        if let Some(last) = spans.last_mut()
            && last.account == self.account
            && last.end_ms == self.start_ms
        {
            last.end_ms = self.end_ms;
        } else {
            spans.push(self);
        }
    }
}

#[derive(Clone, Debug, Eq, PartialEq)]
pub(super) struct PendingUsage {
    pub bytes: u64,
    pub priority_intervals: Vec<DayIntervalMs>,
    pub first_recorded_at: u64,
}

impl PendingUsage {
    fn add_interval(&mut self, interval: DayIntervalMs) {
        // Wall-clock corrections can place a later publication before an earlier one.
        match self.priority_intervals.last_mut() {
            Some(last) if last.0 > interval.0 => {
                self.priority_intervals.push(interval);
                canonicalize(&mut self.priority_intervals);
            }
            Some(last) if last.1 >= interval.0 => {
                last.1 = last.1.max(interval.1);
            }
            _ => self.priority_intervals.push(interval),
        }
    }

    const fn is_due(&self, day: u64, now: u64) -> bool {
        !self.priority_intervals.is_empty()
            || self.bytes >= MICRO_USAGE_FLUSH_BYTES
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
    lookups: Arc<lookup::Requests>,
    records: Arc<Mutex<BTreeMap<Key, PendingUsage>>>,
    // Highest governor checkpoint epoch whose outbox rows have all been
    // delivered (or quarantined) and followed by a fresh authority balance.
    settled_epoch: Arc<AtomicU64>,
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
                    priority_intervals: Vec::new(),
                    first_recorded_at: timestamp,
                });
            drop(records);
        }
    }

    pub(super) fn reporting_issuer(&self) -> Option<Issuer> {
        self.issuer.get().copied()
    }

    pub(super) fn settled_epoch(&self) -> u64 {
        self.settled_epoch.load(Ordering::Acquire)
    }

    pub(super) fn advance_settled_epoch(&self, epoch: u64) {
        self.settled_epoch.fetch_max(epoch, Ordering::Release);
    }

    pub(super) fn record_priority(&self, spans: &[PrioritySpan]) {
        let Some(issuer) = self.reporting_issuer() else {
            return;
        };
        // A fragmented minute can contain thousands of spans. Split and coalesce
        // them before taking the lock shared with completed socket writes.
        let mut records = BTreeMap::new();
        for span in spans {
            for (day, interval) in span.intervals() {
                let timestamp = day * DAY_SECONDS + u64::from(interval.0) / MILLIS_PER_SECOND;
                let entry = records
                    .entry((issuer, span.account, day))
                    .or_insert_with(|| PendingUsage {
                        bytes: 0,
                        priority_intervals: Vec::new(),
                        first_recorded_at: timestamp,
                    });
                entry.first_recorded_at = entry.first_recorded_at.min(timestamp);
                entry.add_interval(interval);
            }
        }
        self.restore(records);
    }

    pub(crate) fn take_entitlement_requests(&self) -> Vec<AccountId> {
        self.lookups.take()
    }

    pub(crate) fn request_entitlement(&self, attribution: Attribution) {
        if let Attribution::Account {
            issuer, account, ..
        } = attribution
            && self.issuer.get() == Some(&issuer)
        {
            self.lookups.request(account);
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
        for (key, mut restored) in records {
            pending
                .entry(key)
                .and_modify(|entry| {
                    entry.bytes = entry.bytes.saturating_add(restored.bytes);
                    if entry.priority_intervals.is_empty() {
                        entry.priority_intervals = std::mem::take(&mut restored.priority_intervals);
                    } else if !restored.priority_intervals.is_empty() {
                        entry.priority_intervals =
                            union(&entry.priority_intervals, &restored.priority_intervals);
                    }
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
