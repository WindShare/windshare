//! Limits belong to the shard, never to a WebSocket or a file transfer.
use crate::{JoinCommand, Refusal, SLOT_COUNT, Slot, SourceBucket};
use alloc::{
    collections::{BTreeMap, VecDeque},
    vec::Vec,
};
use core::time::Duration;

const MINUTE: Duration = Duration::from_secs(60);
const HISTORY: Duration = MINUTE;
const MAX_SOURCES: usize = 8192;
const CLEANUP_INTERVAL: Duration = Duration::from_secs(5);
const MAX_TARGETS: usize = 6;

/// A burst consumes future time, paid back continuously. No refill on a
/// clock regression or extra burst at a fixed window boundary.
#[derive(Default, Clone, Copy)]
pub struct Meter(Duration);

impl Meter {
    pub(crate) fn take(&mut self, now: Duration, cost: Duration, burst: Duration) -> bool {
        let Some(next) = now.max(self.0).checked_add(cost) else {
            return false;
        };
        if next.saturating_sub(now) > burst {
            return false;
        }
        self.0 = next;
        true
    }
}

#[derive(Default)]
pub struct Registrations(Meter);

impl Registrations {
    pub(crate) fn take(&mut self, now: Duration) -> bool {
        const PER_MINUTE: u32 = 24;
        self.0.take(now, MINUTE / PER_MINUTE, MINUTE)
    }
}

#[derive(Default)]
pub struct Joins {
    starts: Meter,
    recovery: Meter,
    targets: Vec<(Slot, Duration)>,
}

impl Joins {
    pub(crate) fn check(&mut self, now: Duration, command: JoinCommand<'_>) -> Result<(), Refusal> {
        const STARTS_PER_MINUTE: u32 = 12;
        const RECOVERIES_PER_MINUTE: u32 = 24;
        let limited = Refusal::RateLimited;
        let slot = match command {
            JoinCommand::Join(slot, _) => slot,
            // Recovery cannot start authentication or distinguish a live slot
            // without an existing submitted attempt ID. Protect it separately.
            JoinCommand::Rejoin(..) => {
                return self
                    .recovery
                    .take(now, MINUTE / RECOVERIES_PER_MINUTE, MINUTE)
                    .then_some(())
                    .ok_or(limited);
            }
            _ => return Ok(()),
        };

        if !self.starts.take(now, MINUTE / STARTS_PER_MINUTE, MINUTE) {
            return Err(limited);
        }

        self.targets.retain(|(_, until)| now < *until);
        let expires = now.saturating_add(MINUTE);
        if let Some((_, until)) = self.targets.iter_mut().find(|(target, _)| *target == slot) {
            *until = expires;
        } else if self.targets.len() < MAX_TARGETS {
            self.targets.push((slot, expires));
        } else {
            return Err(limited);
        }
        Ok(())
    }
}

/// Scope longer cooldowns to one lease. Unrelated customers on the same
/// network and a future holder of this slot must not inherit a penalty.
#[derive(Default)]
pub struct Interruptions(VecDeque<(SourceBucket, Duration)>);

impl Interruptions {
    pub(crate) fn record(&mut self, now: Duration, source: SourceBucket) {
        // Even a non-cooperating sender cannot grow per-lease history.
        const HISTORY_LIMIT: usize = 16;
        if self.0.len() == HISTORY_LIMIT {
            self.0.pop_front();
        }
        self.0.push_back((source, now));
    }

    pub(crate) fn cooling(&self, now: Duration, source: SourceBucket) -> bool {
        const BURST: usize = 2;
        const SUSTAINED: usize = 4;
        const WINDOW: Duration = Duration::from_mins(30);
        let count = |window| {
            self.0
                .iter()
                .filter(|(origin, at)| *origin == source && now.saturating_sub(*at) < window)
                .count()
        };
        count(MINUTE) >= BURST || count(WINDOW) >= SUSTAINED
    }
}

struct Source<T> {
    open: Meter,
    active: usize,
    retain_until: Duration,
    traffic: T,
}

/// Separate pools prevent idle joiners from blocking sender reconnection.
pub struct Pool<T> {
    sources: BTreeMap<SourceBucket, Source<T>>,
    active: usize,
    next_cleanup: Duration,
    global: Meter,
    starts: Meter,
    max_connections: usize,
    per_source: usize,
}

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum Denial {
    Capacity,
    SourceCapacity,
    ConnectionRate,
    SourceRate,
    HistoryFull,
}

impl Pool<Joins> {
    pub(crate) fn check(
        &mut self,
        now: Duration,
        source: SourceBucket,
        command: JoinCommand<'_>,
    ) -> Result<(), Refusal> {
        const STARTS_PER_SECOND: u32 = 256;
        self.traffic(source).check(now, command)?;
        if matches!(command, JoinCommand::Join(..)) && !self.start(now, STARTS_PER_SECOND) {
            return Err(Refusal::Busy);
        }
        Ok(())
    }

    pub(crate) fn receivers() -> Self {
        const PER_SOURCE: usize = 16;
        Self::new(2 * usize::from(SLOT_COUNT), PER_SOURCE)
    }
}

impl Pool<Registrations> {
    pub(crate) fn register(&mut self, now: Duration, source: SourceBucket) -> bool {
        const REGISTRATIONS_PER_SECOND: u32 = 128;
        self.traffic(source).take(now) && self.start(now, REGISTRATIONS_PER_SECOND)
    }

    pub(crate) fn senders() -> Self {
        const PER_SOURCE: usize = 32;
        // Allow a replacement connection while a previous socket is retiring.
        Self::new(2 * usize::from(SLOT_COUNT), PER_SOURCE)
    }
}

impl<T: Default> Pool<T> {
    pub(crate) fn new(max_connections: usize, per_source: usize) -> Self {
        Self {
            sources: BTreeMap::new(),
            active: 0,
            next_cleanup: Duration::ZERO,
            global: Meter::default(),
            starts: Meter::default(),
            max_connections,
            per_source,
        }
    }

    pub(crate) fn open(&mut self, now: Duration, key: SourceBucket) -> Result<(), Denial> {
        const SECOND: Duration = Duration::from_secs(1);
        const OPENS_PER_SECOND: u32 = 256;
        const SOURCE_OPENS_PER_MINUTE: u32 = 48;

        if self.active >= self.max_connections {
            return Err(Denial::Capacity);
        }
        if now >= self.next_cleanup {
            self.sources
                .retain(|_, s| s.active != 0 || now < s.retain_until);
            self.next_cleanup = now.saturating_add(CLEANUP_INTERVAL);
        }
        if self.sources.len() >= MAX_SOURCES && !self.sources.contains_key(&key) {
            return Err(Denial::HistoryFull);
        }
        let mut global = self.global;
        if !global.take(now, SECOND / OPENS_PER_SECOND, SECOND) {
            return Err(Denial::ConnectionRate);
        }
        let source = self.sources.entry(key).or_insert_with(|| Source {
            open: Meter::default(),
            active: 0,
            retain_until: Duration::ZERO,
            traffic: T::default(),
        });
        if source.active >= self.per_source {
            return Err(Denial::SourceCapacity);
        }
        if !source
            .open
            .take(now, MINUTE / SOURCE_OPENS_PER_MINUTE, MINUTE)
        {
            return Err(Denial::SourceRate);
        }
        self.global = global;
        source.active += 1;
        self.active += 1;
        Ok(())
    }

    fn start(&mut self, now: Duration, per_second: u32) -> bool {
        const SECOND: Duration = Duration::from_secs(1);
        self.starts.take(now, SECOND / per_second, SECOND)
    }

    fn traffic(&mut self, key: SourceBucket) -> &mut T {
        &mut self.sources.get_mut(&key).expect("admitted source").traffic
    }

    pub(crate) fn close(&mut self, now: Duration, key: SourceBucket) {
        let source = self.sources.get_mut(&key).expect("admitted source");
        source.active -= 1;
        self.active -= 1;
        source.retain_until = now.saturating_add(HISTORY);
    }
}

#[cfg(test)]
#[path = "rate_tests.rs"]
mod tests;
