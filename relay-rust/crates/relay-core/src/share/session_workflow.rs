use crate::share::{
    ConnectionRef, Control, Error, Observer, Output, RelayDecision, RelaySessionId, RelayStep,
    RoleGate, RoleRequest, Session, ShareRelay,
};
use crate::{
    clock::UnixMillis,
    error_frame::{ErrorFrame, RetryAfter},
    flow::Grant,
    join::JoinRequest,
    lifecycle::{Event, Joined},
    observation::SessionInputKind,
    sessions::{
        Action, Direction, EndReason, Event as SessionEvent, Retirement, RetirementReason,
        SessionAdmitted,
    },
};
use alloc::boxed::Box;
use alloc::vec::Vec;

const ADMISSION_RETRY: RetryAfter = match RetryAfter::from_millis(250) {
    Some(value) => value,
    None => unreachable!(),
};

impl<O: Observer> ShareRelay<O> {
    pub(super) fn join(
        &mut self,
        request: JoinRequest,
        now: UnixMillis,
        step: &mut RelayStep,
        gate: &mut impl RoleGate,
    ) -> Result<(), Error> {
        let connection = request.connection();
        if request.share() != self.identity.share
            || self.lifecycle.phase() != crate::lifecycle::Phase::Published
        {
            self.lifecycle_event(
                Event::CheckJoin(request.share()),
                Some(connection),
                now,
                step,
            );
            return Ok(());
        }
        // Check per-share session and owner flow capacity before invoking RoleGate
        // so saturated shares fail closed in control without spending host receiver slots.
        if !self.sessions.has_capacity(self.limits.sessions) {
            self.trace(
                Some(connection),
                RelayDecision::SessionCapacity {
                    active: self.sessions.active_count(),
                    limit: self.limits.sessions,
                },
                now,
            );
            return Err(self.refuse_join_capacity(connection, now, step));
        }
        if let Some(owner) = self.lifecycle.session_owner()
            && let Some(Err(refusal)) = self
                .generations
                .ledger(&owner.connection())
                .map(crate::flow::ConnectionLedger::check_open_capacity)
        {
            self.trace(
                Some(connection),
                RelayDecision::OwnerFlowCapacity {
                    owner: owner.connection(),
                    refusal,
                },
                now,
            );
            return Err(self.refuse_join_capacity(connection, now, step));
        }
        if let Err((error, retry_after)) =
            self.admit_role(connection, RoleRequest::Receiver, now, gate)
        {
            Self::send(
                step,
                connection,
                Control::Error(ErrorFrame::Admission(retry_after)),
            );
            self.disconnect(connection, now, step);
            return Err(error);
        }
        if !self.declare_capacity(connection, request.receive_capacity(), now, step) {
            return Ok(());
        }
        let session = self
            .sessions
            .allocate(self.limits.sessions)
            .expect("validated session capacity");
        let effects = self.handle_lifecycle(Event::Join { request, session }, now, step);
        match effects.action {
            crate::lifecycle::Action::Joined(joined) => self.install_session(joined, now, step),
            other => {
                self.action(other, Some(connection), now, step);
                Ok(())
            }
        }
    }

    fn refuse_join_capacity(
        &mut self,
        connection: ConnectionRef,
        now: UnixMillis,
        step: &mut RelayStep,
    ) -> Error {
        Self::send(
            step,
            connection,
            Control::Error(ErrorFrame::Admission(ADMISSION_RETRY)),
        );
        self.disconnect(connection, now, step);
        Error::Capacity
    }

    pub(super) fn install_session(
        &mut self,
        joined: Joined,
        now: UnixMillis,
        step: &mut RelayStep,
    ) -> Result<(), Error> {
        let key = joined.session.key();
        match self.open_directions(&joined.session, now, step) {
            Ok(grants) => {
                self.sessions
                    .install(joined.session, &grants.map(|grant| grant.flow));
                Self::send(
                    step,
                    key.receiver(),
                    Control::Descriptor {
                        session: key,
                        record: Box::new(joined.registration.record()),
                    },
                );
                for grant in grants {
                    Self::send(step, grant.flow.permit().source(), Control::Grant(grant));
                }
                Ok(())
            }
            Err(error) => {
                self.trace(Some(key.receiver()), RelayDecision::Rejected(error), now);
                Err(self.refuse_join_capacity(key.receiver(), now, step))
            }
        }
    }

    fn open_directions(
        &mut self,
        session: &Session,
        now: UnixMillis,
        step: &mut RelayStep,
    ) -> Result<[Grant; 2], Error> {
        let mut grants = Vec::new();
        for direction in [Direction::ToSender, Direction::ToReceiver] {
            let route = session
                .check_route(&self.lifecycle, direction, now)
                .map_err(Error::Forward)?;
            let destination = route.permit().destination();
            let result = self
                .generations
                .update_ledger(
                    destination,
                    |ledger| ledger.open(&route, now),
                    &mut self.observer,
                )
                .ok_or(Error::UnknownConnection)
                .and_then(|result| result.map_err(Error::Flow));
            self.apply_delivery_close(destination, now, step);
            match result {
                Ok(grant) => grants.push(grant),
                Err(error) => {
                    // No grant escaped yet, so rollback needs neither a peer notice
                    // nor an I/O acknowledgement: no payload could have been accepted.
                    let retirement = Retirement {
                        session: session.key(),
                        reason: RetirementReason::Ended(EndReason::HostFailed),
                    };
                    for grant in grants {
                        self.generations.update_ledger(
                            grant.flow.destination(),
                            |ledger| {
                                let _ = ledger.retire(retirement, now);
                                let _ = ledger.discarded(grant.flow, now);
                            },
                            &mut self.observer,
                        );
                        self.apply_delivery_close(grant.flow.destination(), now, step);
                    }
                    return Err(error);
                }
            }
        }
        Ok([grants[0], grants[1]])
    }

    pub(super) fn session_event(
        &mut self,
        id: RelaySessionId,
        event: SessionEvent,
        now: UnixMillis,
        step: &mut RelayStep,
    ) -> Option<Action> {
        let deferred = self.cleanup_deferred();
        let effects = self.sessions.handle(
            id,
            &self.lifecycle,
            event,
            deferred,
            now,
            &mut self.observer,
        )?;
        if let Some(retirement) = effects.retirement {
            let flows = self.sessions.entries()[&id].flows;
            for flow in flows {
                let _ = self.generations.update_ledger(
                    flow.destination(),
                    |ledger| ledger.retire(retirement, now),
                    &mut self.observer,
                );
                self.apply_delivery_close(flow.destination(), now, step);
            }
            if !deferred {
                self.release_cleanup(id, now, step);
            }
        }
        Some(effects.action)
    }

    pub(super) fn release_cleanup(
        &mut self,
        id: RelaySessionId,
        _now: UnixMillis,
        step: &mut RelayStep,
    ) {
        if let Some(flows) = self.sessions.release_cleanup(id) {
            for flow in flows {
                if self
                    .generations
                    .ledger(&flow.destination())
                    .is_some_and(|ledger| ledger.snapshot(flow).is_some())
                {
                    step.outputs.push(Output::Discard(flow));
                }
            }
        }
    }

    pub(super) fn cancel_session(
        &mut self,
        participant: ConnectionRef,
        id: RelaySessionId,
        now: UnixMillis,
        step: &mut RelayStep,
    ) -> Result<(), Error> {
        let Some(entry) = self.sessions.entries().get(&id) else {
            return self.discard_collected_session(
                participant,
                id,
                SessionInputKind::Cancellation,
                now,
            );
        };
        let key = entry.session.key();
        let action = self.session_event(
            id,
            SessionEvent::End {
                session: key,
                participant,
                reason: EndReason::Cancelled,
            },
            now,
            step,
        );
        if let Some(Action::Refused(reason)) = action {
            return Err(Error::Session(reason));
        }
        if matches!(action, Some(Action::None)) {
            self.accepted_inbound(participant, now);
        }
        Ok(())
    }

    pub(super) fn admit_session(
        &mut self,
        sender: ConnectionRef,
        frame: SessionAdmitted,
        now: UnixMillis,
        step: &mut RelayStep,
    ) -> Result<(), Error> {
        match self.session_event(
            frame.session(),
            SessionEvent::Admit { sender, frame },
            now,
            step,
        ) {
            Some(Action::Active) => {
                self.accepted_inbound(sender, now);
                Ok(())
            }
            Some(Action::Discard(_)) => Ok(()),
            Some(Action::Refused(reason)) => Err(Error::Session(reason)),
            None => self.discard_collected_session(
                sender,
                frame.session(),
                SessionInputKind::Admission,
                now,
            ),
            Some(Action::Forward(_) | Action::None) => {
                unreachable!("admission must activate or be rejected")
            }
        }
    }

    pub(super) fn discard_collected_session(
        &mut self,
        source: ConnectionRef,
        id: RelaySessionId,
        kind: SessionInputKind,
        now: UnixMillis,
    ) -> Result<(), Error> {
        // Collection can precede frames already in flight on the shared sender.
        // The persisted, never-reused ID watermark avoids unbounded tombstones.
        // No route, credit or liveness is restored by discarding these inputs.
        if u64::from_be_bytes(*id.as_bytes()) > self.sessions.last_issued() {
            return Err(Error::UnknownSession);
        }
        self.trace(
            Some(source),
            RelayDecision::CollectedSessionInput { session: id, kind },
            now,
        );
        Ok(())
    }

    pub(super) fn collect_session(
        &mut self,
        key: crate::sessions::SessionKey,
        now: UnixMillis,
        step: &mut RelayStep,
    ) {
        let collection = self.sessions.collect(key, |flow| {
            self.generations
                .ledger(&flow.destination())
                .and_then(|ledger| ledger.snapshot(flow))
                .map(|snapshot| snapshot.phase)
        });
        if collection == super::sessions::Collection::Released
            && self
                .generations
                .connection(&key.receiver())
                .is_some_and(|entry| entry.phase() != super::ConnectionPhase::Closing)
        {
            self.close(key.receiver(), step);
            self.trace(Some(key.receiver()), RelayDecision::Closing, now);
        }
    }
}
