use super::{Connection, ConnectionRef, Generation, Generations};
use crate::share::{
    Error,
    deadlines::{Deadlines, Key},
};
use crate::{
    clock::UnixMillis, flow::ConnectionLedger, handshake::ConnectionRole, observation::Journal,
    sessions::SessionKey,
};
use alloc::{boxed::Box, vec::Vec};

impl Generations {
    fn oldest_silent_control(&self, now: UnixMillis) -> Option<ConnectionRef> {
        self.entries
            .iter()
            .filter_map(|(&id, entry)| {
                let Generation::Control { socket } = entry else {
                    return None;
                };
                let opened = socket.silent_since()?;
                (opened.saturating_add(crate::share::admission::FIRST_FRAME_GRACE) <= now)
                    .then_some((opened, id))
            })
            .min()
            .map(|(_, id)| id)
    }

    pub(in crate::share) fn connect(
        &mut self,
        connection: ConnectionRef,
        now: UnixMillis,
    ) -> Result<Option<ConnectionRef>, Error> {
        if self.contains(&connection) {
            return Err(Error::UnknownConnection);
        }
        let displaced = if self.usage().controls >= self.limits.handshakes.concurrent {
            Some(self.oldest_silent_control(now).ok_or(Error::Capacity)?)
        } else {
            None
        };
        if !self.attempts.attempt(now) {
            return Err(Error::HandshakeRate);
        }
        // Only a first-frame waiter has no lifecycle or delivery obligations.
        // Commit after charging the newcomer, before accepting its first frame.
        if let Some(previous) = displaced {
            self.detach(previous);
        }
        let socket = Connection::open(now);
        socket.synchronize_deadlines(connection, &mut self.deadlines);
        let deadline = now.saturating_add(crate::share::admission::CONTROL_LIFETIME);
        self.deadlines.set(Key::Control(connection), Some(deadline));
        self.entries
            .insert(connection, Generation::Control { socket });
        Ok(displaced)
    }

    pub(in crate::share) fn prepare_role(
        &self,
        connection: ConnectionRef,
        role: ConnectionRole,
    ) -> Result<Option<ConnectionLedger<Journal>>, Error> {
        match self.entries.get(&connection) {
            Some(Generation::Active { .. }) => return Ok(None),
            Some(Generation::Control { .. }) => {}
            _ => return Err(Error::UnknownConnection),
        }
        let usage = self.usage();
        let (in_use, limit) = match role {
            ConnectionRole::Sender => (usage.senders, self.limits.senders),
            ConnectionRole::Receiver => (usage.receivers, self.limits.receivers),
        };
        if in_use >= limit {
            return Err(Error::Capacity);
        }
        ConnectionLedger::new(
            self.identity.relay,
            connection,
            self.limits.delivery,
            self.limits.retained_flows_per_connection,
            Journal::default(),
        )
        .map(Some)
        .map_err(|_| Error::Configuration)
    }

    pub(in crate::share) fn commit_role(
        &mut self,
        connection: ConnectionRef,
        role: ConnectionRole,
        ledger: ConnectionLedger<Journal>,
    ) {
        let Some(Generation::Control { socket }) = self.entries.remove(&connection) else {
            unreachable!("validated control generation")
        };
        self.entries.insert(
            connection,
            Generation::Active {
                role,
                socket,
                ledger: Box::new(ledger),
            },
        );
        self.deadlines.set(Key::Control(connection), None);
    }

    /// The share revokes authority before detaching. Only control admission can
    /// disappear here: a sender or receiver generation keeps its delivery ledger until cleanup.
    pub(in crate::share) fn detach(&mut self, connection: ConnectionRef) {
        let Some(entry) = self.entries.remove(&connection) else {
            return;
        };
        clear_socket_deadlines(connection, &mut self.deadlines);
        match entry {
            Generation::Control { .. } => {}
            Generation::Active { role, ledger, .. } => {
                self.entries.insert(
                    connection,
                    Generation::Detached {
                        role,
                        ledger,
                        released: false,
                    },
                );
            }
            detached @ Generation::Detached { .. } => {
                self.entries.insert(connection, detached);
            }
        }
    }

    /// Physical release affects only this destination. The caller still joins
    /// cleanup of queues sourced here and held by other destinations.
    pub(in crate::share) fn release(
        &mut self,
        connection: ConnectionRef,
        now: UnixMillis,
        observer: &mut impl crate::observation::Observer,
    ) -> Vec<SessionKey> {
        let Some(Generation::Detached {
            ledger, released, ..
        }) = self.entries.get_mut(&connection)
        else {
            return Vec::new();
        };
        let affected = ledger.flows().map(|(flow, _)| flow.session()).collect();
        let _ = ledger.confirm_closed(connection, now);
        for event in ledger.observer_mut().0.drain(..) {
            observer.observe(event);
        }
        *released = true;
        self.deadlines.set(Key::Ledger(connection), None);
        affected
    }

    /// Called after cross-generation queue quiescence for `PhysicalRelease` hosts.
    pub(in crate::share) fn collect(&mut self, connection: ConnectionRef) -> bool {
        let Some(Generation::Detached {
            ledger,
            released: true,
            ..
        }) = self.entries.get(&connection)
        else {
            return false;
        };
        if ledger.metadata_usage().retained_flows != 0 {
            return false;
        }
        self.remove_detached(connection);
        true
    }

    /// Called after cross-generation queue quiescence for `AfterDiscard` hosts.
    pub(in crate::share) fn release_after_discard(&mut self, connection: ConnectionRef) -> bool {
        let Some(Generation::Detached { ledger, .. }) = self.entries.get(&connection) else {
            return false;
        };
        if !ledger.queues_discarded() {
            return false;
        }
        self.remove_detached(connection);
        true
    }

    fn remove_detached(&mut self, connection: ConnectionRef) {
        self.entries.remove(&connection);
        self.deadlines.set(Key::Ledger(connection), None);
    }
}

pub(super) fn clear_socket_deadlines(connection: ConnectionRef, deadlines: &mut Deadlines) {
    deadlines.set(Key::Handshake(connection), None);
    deadlines.set(Key::Control(connection), None);
    deadlines.set(Key::Liveness(connection), None);
}
