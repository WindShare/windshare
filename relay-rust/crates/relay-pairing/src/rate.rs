//! Limits belong to the shard, never to a WebSocket or a file transfer.
#[cfg(any(test, feature = "hibernation"))]
mod recovery;

use crate::{JoinCommand, Refusal, SLOT_COUNT, Slot, SourceBucket, dirty::Dirty};
use alloc::{
    collections::{BTreeMap, VecDeque},
    vec::Vec,
};
use core::time::Duration;

const MINUTE: Duration = Duration::from_secs(60);
const HISTORY: Duration = MINUTE;
const MAX_SOURCES: usize = 8192;
pub const CONNECTIONS_PER_ROLE: usize = 2 * SLOT_COUNT as usize;
const CLEANUP_INTERVAL: Duration = Duration::from_secs(5);
const MAX_TARGETS: usize = 6;

/// A burst consumes future time, paid back continuously. No refill on a
/// clock regression or extra burst at a fixed window boundary.
#[derive(Default, Clone, Copy)]
#[cfg_attr(
    any(test, feature = "hibernation"),
    derive(serde::Deserialize, serde::Serialize)
)]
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
#[cfg_attr(
    any(test, feature = "hibernation"),
    derive(serde::Deserialize, serde::Serialize)
)]
pub struct Registrations(Meter);

impl Registrations {
    pub(crate) fn take(&mut self, now: Duration) -> bool {
        const PER_MINUTE: u32 = 24;
        self.0.take(now, MINUTE / PER_MINUTE, MINUTE)
    }
}

#[derive(Default)]
#[cfg_attr(
    any(test, feature = "hibernation"),
    derive(serde::Deserialize, serde::Serialize)
)]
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

const HISTORY_LIMIT: usize = 16;
const COOLDOWN_WINDOW: Duration = Duration::from_mins(30);

/// Scope longer cooldowns to one lease. Unrelated customers on the same
/// network and a future holder of this slot must not inherit a penalty.
#[derive(Default)]
#[cfg_attr(
    any(test, feature = "hibernation"),
    derive(serde::Deserialize, serde::Serialize)
)]
pub struct Interruptions(VecDeque<(SourceBucket, Duration)>);

impl Interruptions {
    #[cfg(any(test, feature = "hibernation"))]
    pub(crate) fn expire(&mut self, now: Duration) {
        self.0
            .retain(|(_, at)| now.saturating_sub(*at) < COOLDOWN_WINDOW);
    }

    #[cfg(any(test, feature = "hibernation"))]
    pub(crate) fn is_empty(&self) -> bool {
        self.0.is_empty()
    }

    #[cfg(any(test, feature = "hibernation"))]
    pub(crate) fn valid(&self, now: Duration) -> bool {
        self.0.len() <= HISTORY_LIMIT && self.0.iter().all(|(_, at)| *at <= now)
    }

    pub(crate) fn record(&mut self, now: Duration, source: SourceBucket) {
        // Even a non-cooperating sender cannot grow per-lease history.
        if self.0.len() == HISTORY_LIMIT {
            self.0.pop_front();
        }
        self.0.push_back((source, now));
    }

    pub(crate) fn cooling(&self, now: Duration, source: SourceBucket) -> bool {
        const BURST: usize = 2;
        const SUSTAINED: usize = 4;
        let count = |window| {
            self.0
                .iter()
                .filter(|(origin, at)| *origin == source && now.saturating_sub(*at) < window)
                .count()
        };
        count(MINUTE) >= BURST || count(COOLDOWN_WINDOW) >= SUSTAINED
    }
}

#[derive(Default)]
struct Source<T> {
    open: Meter,
    active: usize,
    retain_until: Duration,
    traffic: T,
}

/// Separate pools prevent idle joiners from blocking sender reconnection.
pub struct Pool<T> {
    sources: BTreeMap<SourceBucket, Source<T>>,
    changed: Dirty<SourceBucket>,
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
        if matches!(command, JoinCommand::Join(..) | JoinCommand::Rejoin(..)) {
            self.changed.mark(source);
        }
        self.traffic(source).check(now, command)?;
        if matches!(command, JoinCommand::Join(..)) && !self.start(now, STARTS_PER_SECOND) {
            return Err(Refusal::Busy);
        }
        Ok(())
    }

    pub(crate) fn receivers() -> Self {
        const PER_SOURCE: usize = 16;
        Self::new(CONNECTIONS_PER_ROLE, PER_SOURCE)
    }
}

impl Pool<Registrations> {
    pub(crate) fn register(&mut self, now: Duration, source: SourceBucket) -> bool {
        const REGISTRATIONS_PER_SECOND: u32 = 128;
        self.changed.mark(source);
        self.traffic(source).take(now) && self.start(now, REGISTRATIONS_PER_SECOND)
    }

    pub(crate) fn senders() -> Self {
        const PER_SOURCE: usize = 32;
        // Allow a replacement connection while a previous socket is retiring.
        Self::new(CONNECTIONS_PER_ROLE, PER_SOURCE)
    }
}

impl<T: Default> Pool<T> {
    pub(crate) fn new(max_connections: usize, per_source: usize) -> Self {
        Self {
            sources: BTreeMap::new(),
            changed: Dirty::default(),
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
            self.sources.retain(|key, s| {
                let keep = s.active != 0 || now < s.retain_until;
                if !keep {
                    self.changed.forget(key);
                }
                keep
            });
            self.next_cleanup = now.saturating_add(CLEANUP_INTERVAL);
        }
        if self.sources.len() >= MAX_SOURCES && !self.sources.contains_key(&key) {
            return Err(Denial::HistoryFull);
        }
        let mut global = self.global;
        if !global.take(now, SECOND / OPENS_PER_SECOND, SECOND) {
            return Err(Denial::ConnectionRate);
        }
        let source = self.sources.entry(key).or_default();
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
        self.changed.mark(key);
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
