use super::{
    ConnectionRef, Control, Observer, RelayDecision, RelayStep, ShareRelay,
    storage::{AfterWrite, TaskKind},
};
use crate::{
    clock::UnixMillis,
    lifecycle::{Action, Event, Expiration, Phase, StopCleanup, StopWork},
    sessions::Event as SessionEvent,
};
use alloc::{boxed::Box, vec::Vec};

impl<O: Observer> ShareRelay<O> {
    /// Which registration can still be affected by administrative termination.
    pub const fn registration_attribution(&self) -> Option<crate::access::Attribution> {
        self.lifecycle.registration_attribution()
    }

    /// The principal whose slot is still occupied at admission time.
    pub fn resident_at(&self, now: UnixMillis) -> Option<crate::access::Attribution> {
        self.lifecycle.resident_at(now)
    }

    /// Authorization precedes the input that discovers a lazy expiration.
    pub fn has_stop_fence(&self, now: UnixMillis) -> bool {
        matches!(self.lifecycle.phase(), Phase::Stopping | Phase::Stopped)
            && !self.lifecycle.stop_expired(now)
    }

    pub(super) fn handle_lifecycle<'f>(
        &mut self,
        event: Event<'f>,
        now: UnixMillis,
        step: &mut RelayStep,
    ) -> crate::lifecycle::Effects<'f> {
        let effects = self.lifecycle.handle(event, now);
        self.flush_lifecycle();
        if let Some(revocation) = effects.revocation {
            let ids: Vec<_> = self.sessions.entries().keys().copied().collect();
            for id in ids {
                self.session_event(id, SessionEvent::Revoke(revocation), now, step);
            }
        }
        if let Some(expiration) = effects.expiration {
            match expiration {
                Expiration::Detached(route) => {
                    self.close(route.lost().connection(), step);
                    self.action(Action::Detached(route), None, now, step);
                }
                Expiration::Released(id) => self.close(id.connection(), step),
                Expiration::Stopped(stopped) => {
                    self.action(Action::RemoveStopped(stopped), None, now, step);
                }
                Expiration::Lapsed(_) => self.enqueue(
                    TaskKind::Write {
                        next: None,
                        after: AfterWrite::None,
                    },
                    step,
                ),
            }
        }
        effects
    }

    /// Dispatches a lifecycle event that cannot promote a role or install a
    /// session. Gated admission paths (`admit_registration` and `join`) must
    /// call `handle_lifecycle` and consume their admission action directly.
    pub(super) fn lifecycle_event(
        &mut self,
        event: Event<'_>,
        requester: Option<ConnectionRef>,
        now: UnixMillis,
        step: &mut RelayStep,
    ) {
        assert!(
            !matches!(
                event,
                Event::Reserve { .. } | Event::BeginResume { .. } | Event::Join { .. }
            ),
            "admission lifecycle events must go through their gated callers"
        );
        let effects = self.handle_lifecycle(event, now, step);
        self.action(effects.action, requester, now, step);
    }

    pub(super) fn action(
        &mut self,
        action: Action<'_>,
        requester: Option<ConnectionRef>,
        now: UnixMillis,
        step: &mut RelayStep,
    ) {
        match action {
            Action::Reserved(_) | Action::ResumeAdmitted(_) | Action::Joined(_) => {
                // Admission actions require RoleGate enforcement and error
                // propagation at their callers (`admit_registration` / `join`)
                // and must never bypass those guards through `action`.
                unreachable!("admission lifecycle action must be consumed by its gated caller")
            }
            Action::Register(request) => {
                self.enqueue(
                    TaskKind::Register {
                        ownership: request.ownership,
                        descriptor: request.descriptor.to_vec(),
                    },
                    step,
                );
            }
            Action::CommitOwnership(commit) => {
                self.enqueue(
                    TaskKind::Write {
                        next: Some(commit.record()),
                        after: AfterWrite::Ownership {
                            id: commit.id(),
                            replaced: commit.replaced(),
                        },
                    },
                    step,
                );
            }
            Action::Registered(registration) => {
                let connection = registration.owner.connection();
                if self.generations.registration_committed(connection) {
                    Self::send(
                        step,
                        connection,
                        Control::Registered(registration.acknowledgement()),
                    );
                }
            }
            Action::Detached(route) => {
                self.enqueue(
                    TaskKind::Write {
                        next: Some(route.record()),
                        after: AfterWrite::None,
                    },
                    step,
                );
            }
            Action::RemoveStopped(stopped) => {
                debug_assert_eq!(self.stored, Some(stopped.record()));
                self.enqueue(
                    TaskKind::Write {
                        next: None,
                        after: AfterWrite::None,
                    },
                    step,
                );
            }
            Action::Stop(work) => self.stop_work(work, now, step),
            Action::Stopped(ack) => {
                if self.generations.connection(&ack.connection()).is_some() {
                    Self::send(
                        step,
                        ack.connection(),
                        Control::Stopped(ack.acknowledgement()),
                    );
                    self.trace(
                        Some(ack.connection()),
                        RelayDecision::StopAcknowledged {
                            stop_id: ack.acknowledgement().stop_id(),
                            unsettled_generations: self.generations.unsettled_count(),
                        },
                        now,
                    );
                    // STOP has no delivery capacity or continuing control role.
                    // Closing after the response also makes its recovery record
                    // terminal instead of masquerading as a data participant.
                    self.close(ack.connection(), step);
                }
            }
            Action::Released(id) => self.close(id.connection(), step),
            Action::Refused(reason) => {
                if let Some(connection) = requester {
                    if let Some(frame) = reason.frame() {
                        Self::send(step, connection, Control::Error(frame));
                    }
                    self.disconnect(connection, now, step);
                }
            }
            Action::JoinReady(_) | Action::None => {}
        }
    }

    fn stop_work(&mut self, work: StopWork, now: UnixMillis, step: &mut RelayStep) {
        match work {
            StopWork::Persist(pending) => self.enqueue(
                TaskKind::Write {
                    next: Some(pending.record()),
                    after: AfterWrite::Stop(Box::new(work)),
                },
                step,
            ),
            StopWork::Commit(commit) => self.enqueue(
                TaskKind::Write {
                    next: Some(commit.stopped().record()),
                    after: AfterWrite::Stop(Box::new(work)),
                },
                step,
            ),
            StopWork::Retire(pending) => {
                let mut connections = Vec::new();
                match pending.cleanup() {
                    StopCleanup::None => {}
                    StopCleanup::Owner(connection) => {
                        connections.push(connection);
                        for ledger in self.generations.ledgers() {
                            connections.extend(ledger.flows().filter_map(|(flow, _)| {
                                (flow.session().sender() == connection)
                                    .then_some(flow.session().receiver())
                            }));
                        }
                    }
                    StopCleanup::Reservation(id) => {
                        connections.push(id.connection());
                    }
                }
                let deferred: Vec<_> = self
                    .sessions
                    .entries()
                    .values()
                    .filter(|entry| entry.deferred)
                    .map(|entry| entry.session.key().wire_id())
                    .collect();
                for id in deferred {
                    if let Some(entry) = self.sessions.entries().get(&id) {
                        connections.push(entry.session.key().receiver());
                    }
                    self.release_cleanup(id, now, step);
                }
                connections.sort_unstable();
                connections.dedup();
                for &connection in &connections {
                    self.close(connection, step);
                }
                // The serialized storage queue confirmed every earlier ownership
                // write before persisting STOP. Only queue discard remains here.
                self.stop_barrier = Some(work);
            }
        }
    }

    pub(super) fn cleanup_deferred(&self) -> bool {
        self.lifecycle.phase() == Phase::Stopping && self.stop_barrier.is_none()
    }
}
