//! Recovery for hosts that can keep WebSocket connections alive while evicting the shard.
//!
//! Keep one authoritative row per slot. Use the same trusted deployment namespace
//! and never reuse a socket ID across wakes. Replace changed rows atomically in
//! event order, including deletions, before exposing effects. On storage failure
//! discard the runtime and reload the last committed rows. Attachments alone
//! cannot establish ownership. Never accept these bytes from clients or log them.
//!
//! Only the source limiter needs short-lived history independent of leases.
//! Writer queues, subsecond throughput meters and forwarded bodies are local to
//! the running host. Complete or discard all writes before yielding to sleep.
use crate::{ATTEMPT_BYTES, AttemptId, Frame, Service, Slot, Socket, SourceBucket};
use alloc::vec::Vec;
use core::time::Duration;
use serde::{Deserialize, Serialize, de::DeserializeOwned};

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum RecoveryError {
    InvalidTrust,
    InvalidLease,
    InvalidLimit,
    DuplicateSocket,
    Capacity,
    Unsettled,
}

/// Only aggregate counts are safe to emit in a host recovery trace.
#[derive(Default, Debug, Serialize)]
pub struct Report {
    pub restored_sockets: usize,
    pub rejected_sockets: usize,
    pub expired_leases: usize,
    pub revoked_leases: usize,
    pub detached_leases: usize,
    pub abandoned_reservations: usize,
    pub lost_receivers: usize,
}

#[must_use]
pub struct Restored {
    pub service: Service,
    pub report: Report,
    /// Dispatch before draining closes. Missing receivers may release a
    /// sender-side handshake, but cannot cancel a submitted delivery.
    pub departures: Vec<Frame>,
}

#[must_use]
pub struct Checkpoint {
    /// A missing value is a deletion, including releases and expired slots.
    pub leases: Vec<(Slot, Option<Vec<u8>>)>,
    pub limits: Vec<LimitUpdate>,
    /// Update directly on these live sockets. Never write to the lease store.
    pub attachments: Vec<(Socket, Vec<u8>)>,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, PartialOrd, Ord, Serialize, Deserialize)]
pub enum LimitKey {
    Sender(SourceBucket),
    Receiver(SourceBucket),
}

#[must_use]
pub struct LimitUpdate {
    pub key: LimitKey,
    pub expires: Duration,
    pub bytes: Vec<u8>,
}

// A new format must be an explicit storage migration, never a guessed
// interpretation of an old phase or a reset of the lease epoch.
#[derive(Serialize, Deserialize)]
enum Version<T> {
    V1(T),
}

pub(crate) fn encode<T: Serialize>(value: T) -> Vec<u8> {
    serde_json::to_vec(&Version::V1(value)).expect("bounded pairing metadata")
}

pub(crate) fn decode<T: DeserializeOwned>(bytes: &[u8], limit: usize) -> Option<T> {
    if bytes.len() > limit {
        return None;
    }
    let Version::V1(value) = serde_json::from_slice(bytes).ok()?;
    Some(value)
}

impl TryFrom<u16> for Slot {
    type Error = &'static str;

    fn try_from(value: u16) -> Result<Self, Self::Error> {
        Self::new(value).ok_or("invalid slot")
    }
}

impl TryFrom<[u8; ATTEMPT_BYTES]> for AttemptId {
    type Error = &'static str;

    fn try_from(bytes: [u8; ATTEMPT_BYTES]) -> Result<Self, Self::Error> {
        Self::new(bytes).ok_or("invalid attempt")
    }
}
