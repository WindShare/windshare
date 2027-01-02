use super::{Endpoint, FIRST_COMMAND, Lifetime, Peer, SENDER_IDLE, Service};
use crate::{
    AttemptId, Event, Grant, Policy, Quotas, Slot, Socket, SourceBucket,
    hibernation::{Checkpoint, LimitKey, RecoveryError, Report, Restored, decode, encode},
    rate::CONNECTIONS_PER_ROLE,
    routing::{Receiver, Sender},
};
use alloc::{
    collections::{BTreeMap, BTreeSet},
    vec::Vec,
};
use core::time::Duration;
use serde::{Deserialize, Serialize};

const MAX_ATTACHMENT_BYTES: usize = 1024;

#[derive(Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
struct Attachment {
    socket: Socket,
    source: SourceBucket,
    role: Role,
}

#[derive(Serialize, Deserialize)]
enum Role {
    Sender {
        grant: Grant,
        latest: u32,
        deadline: Duration,
    },
    Waiting {
        deadline: Duration,
    },
    Receiving {
        slot: Slot,
        attempt: AttemptId,
    },
}

impl Service {
    fn attachment(&self, socket: Socket) -> Option<Vec<u8>> {
        let peer = self.peers.get(&socket)?;
        let role = match (&peer.endpoint, &peer.lifetime) {
            (Endpoint::Sender { sender, grant }, Lifetime::Until(deadline)) => Role::Sender {
                grant: *grant,
                latest: sender.latest(),
                deadline: *deadline,
            },
            (Endpoint::Receiver(_), Lifetime::Until(deadline)) => Role::Waiting {
                deadline: *deadline,
            },
            (Endpoint::Receiver(receiver), Lifetime::Attempt) => {
                let route = receiver.route()?;
                Role::Receiving {
                    slot: route.lease.slot,
                    attempt: route.attempt,
                }
            }
            _ => return None,
        };
        Some(encode(Attachment {
            socket,
            source: peer.source,
            role,
        }))
    }

    /// Drain once per serialized event, including wake and cleanup. Stage
    /// writes in a host-owned output buffer before calling `written`. Persist
    /// the checkpoint before releasing the buffer to the network.
    ///
    /// # Errors
    /// Refuses an event boundary with queued writes or outstanding closes.
    pub fn checkpoint(&mut self, now: Duration) -> Result<Checkpoint, RecoveryError> {
        if self.traffic.pending() || !self.shard.closed.is_empty() {
            return Err(RecoveryError::Unsettled);
        }
        let mut limits = Vec::new();
        self.registrations
            .updates(now, LimitKey::Sender, &mut limits);
        self.joins.updates(now, LimitKey::Receiver, &mut limits);
        Ok(Checkpoint {
            leases: self.shard.changes(now),
            limits,
            attachments: self
                .changed
                .take()
                .into_iter()
                .filter_map(|socket| Some((socket, self.attachment(socket)?)))
                .collect(),
        })
    }

    /// Read current rows, then reconcile with the independently enumerated
    /// live sockets. Include surviving sockets with missing attachments so
    /// the host gets an explicit close obligation. Time is absolute.
    ///
    /// # Errors
    /// Reject ambiguous inventories and corrupt durable state. A missing or
    /// invalid attachment only retires the affected connection.
    pub fn restore<'a>(
        now: Duration,
        policy: Policy,
        quotas: Quotas,
        leases: impl IntoIterator<Item = (Slot, &'a [u8])>,
        limits: impl IntoIterator<Item = (LimitKey, &'a [u8])>,
        surviving: impl IntoIterator<Item = (Socket, Option<&'a [u8]>)>,
    ) -> Result<Restored, RecoveryError> {
        let mut service = Self::new(policy, quotas);
        for (slot, bytes) in leases {
            service.shard.load(now, slot, bytes)?;
        }
        for (key, bytes) in limits {
            match key {
                LimitKey::Sender(source) => service
                    .registrations
                    .load_registrations(now, source, bytes)?,
                LimitKey::Receiver(source) => service.joins.load_joins(now, source, bytes)?,
            }
        }
        let mut live = BTreeSet::new();
        let mut receivers = BTreeMap::new();
        for (socket, bytes) in surviving {
            if !live.insert(socket) {
                return Err(RecoveryError::DuplicateSocket);
            }
            if live.len() > 2 * CONNECTIONS_PER_ROLE {
                return Err(RecoveryError::Capacity);
            }
            let Some(attachment) = bytes
                .and_then(|b| decode::<Attachment>(b, MAX_ATTACHMENT_BYTES))
                .filter(|a| a.socket == socket)
            else {
                continue;
            };
            if let Role::Sender {
                grant,
                latest,
                deadline,
            } = attachment.role
            {
                service.attach_sender(now, socket, attachment.source, grant, latest, deadline)?;
            } else {
                receivers.insert(socket, attachment);
            }
        }
        service.reconcile(now, live, receivers)
    }

    fn attach_sender(
        &mut self,
        now: Duration,
        socket: Socket,
        source: SourceBucket,
        grant: Grant,
        latest: u32,
        deadline: Duration,
    ) -> Result<(), RecoveryError> {
        let Ok(owner) = self.policy.admit(now, source, grant) else {
            return Ok(());
        };
        let max_idle = if latest == 0 {
            FIRST_COMMAND
        } else {
            SENDER_IDLE
        };
        if now < deadline && deadline <= now.saturating_add(max_idle) {
            self.registrations.reattach(source)?;
            self.peers.insert(
                socket,
                Peer {
                    source,
                    endpoint: Endpoint::Sender {
                        sender: Sender::restored(socket, owner, latest),
                        grant,
                    },
                    lifetime: Lifetime::Until(deadline),
                },
            );
        }
        Ok(())
    }

    fn reconcile(
        mut self,
        now: Duration,
        live: BTreeSet<Socket>,
        receivers: BTreeMap<Socket, Attachment>,
    ) -> Result<Restored, RecoveryError> {
        let mut report = Report::default();
        let mut routes = self.shard.rebind(
            now,
            self.policy,
            |socket| match &self.peers.get(&socket)?.endpoint {
                Endpoint::Sender { sender, .. } => Some(sender.owner),
                Endpoint::Receiver(_) => None,
            },
            &mut report,
        )?;
        for (socket, a) in receivers {
            let (receiver, lifetime) = match (a.role, routes.get(&socket)) {
                (Role::Waiting { deadline }, None)
                    if now < deadline && deadline <= now.saturating_add(FIRST_COMMAND) =>
                {
                    (Receiver::new(socket, a.source), Lifetime::Until(deadline))
                }
                (Role::Receiving { slot, attempt }, Some(route))
                    if slot == route.lease.slot && attempt == route.attempt =>
                {
                    (
                        Receiver::restored(socket, a.source, *route),
                        Lifetime::Attempt,
                    )
                }
                _ => continue,
            };
            routes.remove(&socket);
            self.joins.reattach(a.source)?;
            self.peers.insert(
                socket,
                Peer {
                    source: a.source,
                    endpoint: Endpoint::Receiver(receiver),
                    lifetime,
                },
            );
        }
        let mut departures = Vec::new();
        report.lost_receivers = routes.len();
        for (socket, route) in routes {
            // As for a normal disconnect, the handshake timeout is the
            // fallback if the sender's queue cannot hold a departure.
            if let Some(f) = self.shard.depart(now, route, socket)
                && let Ok(frame) = self.enqueue(
                    now,
                    f.sender,
                    Event::Forwarded(route.attempt),
                    f.event.encode(route),
                )
            {
                departures.push(frame);
            }
        }
        self.shard
            .closed
            .extend(live.into_iter().filter(|s| !self.peers.contains_key(s)));
        report.restored_sockets = self.peers.len();
        report.rejected_sockets = self.shard.closed.len();
        Ok(Restored {
            service: self,
            report,
            departures,
        })
    }
}
