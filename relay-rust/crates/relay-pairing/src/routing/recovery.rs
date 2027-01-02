use super::{
    Attempts, Binding, Duration, Lease, Lifetime, Mode, Owner, RESERVATION, Receiver, Record,
    Route, SINGLE_WINDOW, Sender, Shard, Slot, Socket, SourceBucket, TTL, Token,
};
use crate::{
    Policy, TOKEN_BYTES,
    hibernation::{RecoveryError, Report, decode, encode},
};
use alloc::{collections::BTreeMap, vec::Vec};
use serde::{Deserialize, Serialize};

// Includes two attempts and the full per-lease interruption history. Bound
// untrusted storage input before deserializing any variable-size field.
const MAX_LEASE_BYTES: usize = 4096;

#[derive(Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
struct Row<B, A> {
    slot: Slot,
    token: [u8; TOKEN_BYTES],
    charge: Owner,
    expires: Duration,
    binding: B,
    attempts: A,
}

impl Record {
    fn encode(&mut self, now: Duration) -> Vec<u8> {
        // A reusable lease may outlive the cooldown by days.
        self.attempts.expire_history(now);
        // The bearer is confined to this row. Lease and Token deliberately
        // have no general-purpose serializer, including in a socket attachment.
        encode(Row {
            slot: self.lease.slot,
            token: self.lease.token.0,
            charge: self.charge,
            expires: self.expires,
            binding: &self.binding,
            attempts: &self.attempts,
        })
    }

    fn decode(now: Duration, slot: Slot, bytes: &[u8]) -> Option<Self> {
        let row: Row<Binding, Attempts> = decode(bytes, MAX_LEASE_BYTES)?;
        if row.slot != slot {
            return None;
        }
        let token = Token::new(row.token)?;
        let valid = match row.binding {
            Binding::Reserved(..) => {
                row.expires <= now.saturating_add(RESERVATION) && row.attempts.is_empty()
            }
            Binding::Active {
                sender,
                ref lifetime,
                ..
            } => {
                let lifetime_ok = match lifetime {
                    Lifetime::SingleUntil(end) => {
                        row.expires <= *end && *end <= now.saturating_add(SINGLE_WINDOW)
                    }
                    Lifetime::Reusable => true,
                };
                lifetime_ok
                    && row.expires <= now.saturating_add(TTL)
                    && row.attempts.valid(now, sender.is_some())
            }
        };
        valid.then_some(Self {
            lease: Lease { slot, token },
            charge: row.charge,
            expires: row.expires,
            binding: row.binding,
            attempts: row.attempts,
        })
    }
}

impl Sender {
    pub(crate) fn restored(socket: Socket, owner: Owner, latest: u32) -> Self {
        Self {
            socket,
            owner,
            latest,
        }
    }

    pub(crate) fn latest(&self) -> u32 {
        self.latest
    }
}

impl Receiver {
    pub(crate) fn restored(socket: Socket, source: SourceBucket, route: Route) -> Self {
        Self {
            socket,
            source,
            route: Some(route),
        }
    }

    pub(crate) fn route(&self) -> Option<Route> {
        self.route
    }
}

impl Shard {
    pub(crate) fn changes(&mut self, now: Duration) -> Vec<(Slot, Option<Vec<u8>>)> {
        self.changed
            .take()
            .into_iter()
            .map(|slot| {
                (
                    slot,
                    self.slots.get_mut(&slot).map(|record| record.encode(now)),
                )
            })
            .collect()
    }

    pub(crate) fn load(
        &mut self,
        now: Duration,
        slot: Slot,
        bytes: &[u8],
    ) -> Result<(), RecoveryError> {
        let record = Record::decode(now, slot, bytes).ok_or(RecoveryError::InvalidLease)?;
        if self.slots.insert(slot, record).is_some() {
            return Err(RecoveryError::InvalidLease);
        }
        Ok(())
    }

    // The stored row is authoritative, never the socket's view of its leases.
    // A resume may have superseded a still-open socket just before eviction.
    pub(crate) fn rebind(
        &mut self,
        now: Duration,
        policy: Policy,
        owner: impl Fn(Socket) -> Option<Owner>,
        report: &mut Report,
    ) -> Result<BTreeMap<Socket, Route>, RecoveryError> {
        let before = self.slots.len();
        self.reap(now);
        report.expired_leases = before - self.slots.len();
        self.slots.retain(|&slot, record| {
            let mode = if record.reusable() {
                Mode::Reusable
            } else {
                Mode::Single
            };
            if !policy.permits(record.charge, mode) {
                self.changed.mark(slot);
                report.revoked_leases += 1;
                return false;
            }
            let Some(socket) = record.owner() else {
                return true;
            };
            if owner(socket).is_some_and(|candidate| record.charge.matches(candidate)) {
                return true;
            }
            self.changed.mark(slot);
            if record.detach(&mut self.closed) {
                report.detached_leases += 1;
                true
            } else {
                report.abandoned_reservations += 1;
                false
            }
        });
        // Only the live inventory can tell us which of these need closing.
        self.closed.clear();
        let mut routes = BTreeMap::new();
        for record in self.slots.values() {
            for (socket, attempt) in record.attempts.receivers() {
                let route = Route {
                    lease: record.lease,
                    attempt,
                };
                if routes.insert(socket, route).is_some() {
                    return Err(RecoveryError::InvalidLease);
                }
            }
        }
        Ok(routes)
    }
}
