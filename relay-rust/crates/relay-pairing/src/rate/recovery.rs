use super::{
    Duration, HISTORY, Joins, MAX_SOURCES, MAX_TARGETS, Meter, Pool, Registrations, Source,
    SourceBucket,
};
use crate::hibernation::{LimitKey, LimitUpdate, RecoveryError, decode, encode};
use alloc::vec::Vec;
use serde::{Deserialize, Serialize, de::DeserializeOwned};

const MAX_LIMIT_BYTES: usize = 2048;

#[derive(Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
struct History<T> {
    source: SourceBucket,
    expires: Duration,
    open: Meter,
    traffic: T,
}

impl<T: Default> Pool<T> {
    // Count only surviving sockets. Charging an upgrade again on every
    // wake would eventually evict healthy senders behind the same NAT.
    pub(crate) fn reattach(&mut self, key: SourceBucket) -> Result<(), RecoveryError> {
        if self.active >= self.max_connections
            || (self.sources.len() >= MAX_SOURCES && !self.sources.contains_key(&key))
        {
            return Err(RecoveryError::Capacity);
        }
        let source = self.sources.entry(key).or_default();
        if source.active >= self.per_source {
            return Err(RecoveryError::Capacity);
        }
        source.active += 1;
        self.active += 1;
        Ok(())
    }

    pub(crate) fn updates(
        &mut self,
        now: Duration,
        key: fn(SourceBucket) -> LimitKey,
        updates: &mut Vec<LimitUpdate>,
    ) where
        T: Serialize,
    {
        let expires = now.saturating_add(HISTORY);
        for source in self.changed.take() {
            if let Some(state) = self.sources.get(&source) {
                updates.push(LimitUpdate {
                    key: key(source),
                    expires,
                    bytes: encode(History {
                        source,
                        expires,
                        open: state.open,
                        traffic: &state.traffic,
                    }),
                });
            }
        }
    }

    fn load(
        &mut self,
        now: Duration,
        key: SourceBucket,
        bytes: &[u8],
        valid: impl FnOnce(&T, Duration) -> bool,
    ) -> Result<(), RecoveryError>
    where
        T: DeserializeOwned,
    {
        let invalid = RecoveryError::InvalidLimit;
        let history: History<T> = decode(bytes, MAX_LIMIT_BYTES).ok_or(invalid)?;
        let expires = history.expires;
        if history.source != key
            || expires > now.saturating_add(HISTORY)
            || history.open.0 > expires
            || !valid(&history.traffic, expires)
        {
            return Err(invalid);
        }
        if now >= expires {
            return Ok(());
        }
        if self.sources.len() >= MAX_SOURCES || self.sources.contains_key(&key) {
            return Err(RecoveryError::Capacity);
        }
        self.sources.insert(
            key,
            Source {
                open: history.open,
                traffic: history.traffic,
                retain_until: expires,
                active: 0,
            },
        );
        Ok(())
    }
}

impl Pool<Joins> {
    pub(crate) fn load_joins(
        &mut self,
        now: Duration,
        key: SourceBucket,
        bytes: &[u8],
    ) -> Result<(), RecoveryError> {
        self.load(now, key, bytes, |traffic, expires| {
            traffic.starts.0 <= expires
                && traffic.recovery.0 <= expires
                && traffic.targets.len() <= MAX_TARGETS
                && traffic.targets.iter().all(|(_, until)| *until <= expires)
        })
    }
}

impl Pool<Registrations> {
    pub(crate) fn load_registrations(
        &mut self,
        now: Duration,
        key: SourceBucket,
        bytes: &[u8],
    ) -> Result<(), RecoveryError> {
        self.load(now, key, bytes, |registrations, expires| {
            registrations.0.0 <= expires
        })
    }
}
