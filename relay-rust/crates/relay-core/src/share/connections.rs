use super::admission::ADMISSION_RETRY;
use super::generations::Connection;
use super::{
    Admission, ChallengeRequest, ConnectionPhase, ConnectionRef, Control, Error, Observer, Output,
    RelayDecision, RelayStep, RoleGate, RoleRequest, RuntimeStatus, ShareRelay,
};
use crate::{
    clock::UnixMillis,
    error_frame::ErrorFrame,
    handshake::{AdmissionRequest, ChallengeStep, CloseReason, Outcome, Step as HandshakeStep},
    lifecycle::{Cancellation, Event},
    registration::{RegisterInit, RegistrationMode},
    sessions::{EndReason, Event as SessionEvent},
};
use alloc::vec::Vec;

impl<O: Observer> ShareRelay<O> {
    pub(super) fn is_termination_request(&self, input: &super::Input<'_>) -> bool {
        match input {
            super::Input::Terminate { .. } => true,
            super::Input::Control { connection, .. } => self
                .generations
                .connection(connection)
                .is_some_and(Connection::awaiting_stop_proof),
            _ => false,
        }
    }

    pub(super) fn connect(
        &mut self,
        connection: ConnectionRef,
        now: UnixMillis,
        step: &mut RelayStep,
    ) -> Result<(), Error> {
        let result = match self.runtime {
            RuntimeStatus::Running => self.generations.connect(connection, now),
            RuntimeStatus::ReloadRequired => Err(Error::Unavailable),
        };
        let decision = match result {
            Ok(()) => Some(RelayDecision::Connected),
            Err(Error::Capacity) => {
                // The first frame (including STOP) hasn't arrived yet. A bare close
                // would hide a retryable refusal behind an ambiguous transport error.
                Self::send(
                    step,
                    connection,
                    Control::Error(ErrorFrame::Admission(ADMISSION_RETRY)),
                );
                Some(RelayDecision::ControlCapacity {
                    usage: self.connection_usage(),
                })
            }
            Err(Error::HandshakeRate) => Some(RelayDecision::HandshakeRateLimited),
            Err(_) => None,
        };
        if let Some(decision) = decision {
            self.trace(Some(connection), decision, now);
        }
        // A refused socket has no generation to disconnect. Never close a live duplicate.
        if result.is_err() && self.generations.connection(&connection).is_none() {
            step.outputs.push(Output::Close(connection));
        }
        result
    }

    pub(super) fn authorizing(
        &mut self,
        request: &crate::access::RegistrationRequest,
        now: UnixMillis,
        step: &mut RelayStep,
    ) -> Result<(), Error> {
        if self.runtime == RuntimeStatus::ReloadRequired {
            return Err(Error::Unavailable);
        }
        let connection = request.connection();
        match self
            .generations
            .begin_authorization(connection, request.init(), now)
        {
            Ok(Ok(())) => Ok(()),
            Ok(Err(reason)) => {
                self.close_handshake(connection, reason, now, step);
                Err(Error::Unavailable)
            }
            Err(error) => {
                self.disconnect(connection, now, step);
                Err(error)
            }
        }
    }

    pub(super) fn register(
        &mut self,
        authorization: crate::access::RegistrationAuthorization,
        now: UnixMillis,
        step: &mut RelayStep,
        gate: &mut impl RoleGate,
    ) -> Result<(), Error> {
        if self.runtime == RuntimeStatus::ReloadRequired {
            return Err(Error::Unavailable);
        }
        let connection = authorization.connection();
        // Verify connection existence and handshake phase before consuming policy
        // so retired sockets never emit error frames and non-first-frame protocol
        // violations do not become policy refusal oracles.
        match self.generations.check_registration_ready(connection) {
            Ok(Ok(())) => {}
            Ok(Err(reason)) => {
                self.close_handshake(connection, reason, now, step);
                return Err(Error::Unavailable);
            }
            Err(error) => {
                self.disconnect(connection, now, step);
                return Err(error);
            }
        }
        let (init, attribution) = match authorization.consume(now) {
            Ok(authorized) => authorized,
            Err(refusal) => {
                self.trace(
                    Some(connection),
                    RelayDecision::RegistrationRefused(refusal),
                    now,
                );
                Self::send(step, connection, Control::Error(refusal));
                self.disconnect(connection, now, step);
                return Err(Error::Unavailable);
            }
        };
        let handshake =
            match self
                .generations
                .receive_registration(connection, init, attribution, now)
            {
                Ok(HandshakeStep::Close(reason)) => {
                    self.close_handshake(connection, reason, now, step);
                    return Err(Error::Unavailable);
                }
                Ok(handshake) => handshake,
                Err(error) => {
                    self.disconnect(connection, now, step);
                    return Err(error);
                }
            };
        self.trace(
            Some(connection),
            RelayDecision::RegistrationAuthorized(attribution),
            now,
        );
        self.handshake_step(connection, handshake, now, step, gate)
    }

    pub(super) fn control(
        &mut self,
        connection: ConnectionRef,
        frame: &[u8],
        now: UnixMillis,
        step: &mut RelayStep,
        gate: &mut impl RoleGate,
    ) -> Result<(), Error> {
        if self.runtime == RuntimeStatus::ReloadRequired {
            return Err(Error::Unavailable);
        }
        let phase = self
            .generations
            .connection(&connection)
            .map(Connection::phase);
        if matches!(
            phase,
            Some(
                ConnectionPhase::Established | ConnectionPhase::Stopping | ConnectionPhase::Closing
            )
        ) {
            return self.connection_control(connection, frame, now, step);
        }
        let handshake = match self.generations.receive_handshake(connection, frame, now) {
            Ok(step) => step,
            Err(error) => {
                self.disconnect(connection, now, step);
                return Err(error);
            }
        };
        self.handshake_step(connection, handshake, now, step, gate)
    }

    pub(super) fn challenge(
        &mut self,
        connection: ConnectionRef,
        seed: crate::challenge::ChallengeSeed,
        now: UnixMillis,
        step: &mut RelayStep,
    ) -> Result<(), Error> {
        match self.generations.challenge(connection, seed, now)? {
            ChallengeStep::SendChallenge(bytes) => {
                Self::send(step, connection, Control::Challenge(bytes.to_vec()));
            }
            ChallengeStep::Close(reason) => {
                self.close_handshake(connection, reason, now, step);
            }
        }
        Ok(())
    }

    fn offer_admission(
        &mut self,
        connection: ConnectionRef,
        admission: Admission,
        step: &mut RelayStep,
    ) {
        if !self.generations.offer_admission(connection, admission) {
            return;
        }
        step.outputs.push(Output::ChallengeNeeded(ChallengeRequest {
            connection,
            incarnation: self.identity.incarnation,
        }));
    }

    pub(super) fn close_handshake(
        &mut self,
        connection: ConnectionRef,
        reason: CloseReason,
        now: UnixMillis,
        step: &mut RelayStep,
    ) {
        self.trace(
            Some(connection),
            RelayDecision::HandshakeClosed(reason),
            now,
        );
        self.disconnect(connection, now, step);
    }

    fn handshake_step(
        &mut self,
        connection: ConnectionRef,
        handshake: HandshakeStep<'_>,
        now: UnixMillis,
        step: &mut RelayStep,
        gate: &mut impl RoleGate,
    ) -> Result<(), Error> {
        match handshake {
            HandshakeStep::AwaitFrame => {}
            HandshakeStep::RequestAdmission(request) => {
                return self.request_admission(connection, request, now, step, gate);
            }
            HandshakeStep::Complete(outcome) => match outcome {
                Outcome::Publish(publication) => {
                    self.lifecycle_event(Event::Publish(publication), Some(connection), now, step);
                }
                Outcome::Resume(resumption) => {
                    self.lifecycle_event(Event::Resume(resumption), Some(connection), now, step);
                }
                Outcome::Stop(authority) => self.lifecycle_event(
                    Event::Stop {
                        connection,
                        authority,
                    },
                    Some(connection),
                    now,
                    step,
                ),
                Outcome::Join(request) => return self.join(request, now, step, gate),
            },
            HandshakeStep::Refuse(error) => {
                Self::send(step, connection, Control::Error(error));
                self.disconnect(connection, now, step);
            }
            HandshakeStep::Close(reason) => {
                self.close_handshake(connection, reason, now, step);
            }
        }
        Ok(())
    }

    fn request_admission(
        &mut self,
        connection: ConnectionRef,
        request: AdmissionRequest,
        now: UnixMillis,
        step: &mut RelayStep,
        gate: &mut impl RoleGate,
    ) -> Result<(), Error> {
        let deadline = self
            .generations
            .connection(&connection)
            .and_then(Connection::handshake_deadline);
        let Some(deadline) = deadline else {
            self.disconnect(connection, now, step);
            return Ok(());
        };
        match request {
            AdmissionRequest::Registration(init) => {
                let event = match init.mode() {
                    RegistrationMode::Fresh => {
                        let attribution = self
                            .generations
                            .connection(&connection)
                            .and_then(Connection::fresh_attribution);
                        let Some(attribution) = attribution else {
                            Self::send(step, connection, Control::Error(ErrorFrame::AccessDenied));
                            self.disconnect(connection, now, step);
                            return Ok(());
                        };
                        Event::Reserve {
                            connection,
                            init,
                            deadline,
                            attribution,
                        }
                    }
                    RegistrationMode::Resume => Event::BeginResume {
                        connection,
                        init,
                        deadline,
                    },
                };
                self.admit_registration(connection, event, now, step, gate)
            }
            AdmissionRequest::Stop(init) => {
                if init.route().share_id() == self.identity.share {
                    self.offer_admission(connection, Admission::Stop, step);
                } else {
                    self.disconnect(connection, now, step);
                }
                Ok(())
            }
        }
    }

    /// Promote a sender out of the control pool only after lifecycle validation
    /// confirms a vacant fresh reservation or an incumbent resume commitment,
    /// keeping unauthenticated frames and absent-share probes in control.
    fn admit_registration(
        &mut self,
        connection: ConnectionRef,
        event: Event<'_>,
        now: UnixMillis,
        step: &mut RelayStep,
        gate: &mut impl RoleGate,
    ) -> Result<(), Error> {
        let effects = self.handle_lifecycle(event, now, step);
        match effects.action {
            crate::lifecycle::Action::Reserved(reservation) => {
                let id = reservation.id();
                let init = *reservation.init();
                match self.admit_sender_role(connection, &init, now, step, gate) {
                    Ok(true) => {
                        self.offer_admission(connection, Admission::Fresh(reservation), step);
                        Ok(())
                    }
                    Ok(false) => {
                        self.cancel_reservation(id, now, step);
                        Ok(())
                    }
                    Err(error) => {
                        self.cancel_reservation(id, now, step);
                        Err(error)
                    }
                }
            }
            crate::lifecycle::Action::ResumeAdmitted(attempt) => {
                if !attempt.targets_incumbent() {
                    // Absent-share probes can only authenticate and return NotFound;
                    // keep them in control so random-share probes cannot spend sender slots.
                    self.offer_admission(connection, Admission::Resume(attempt), step);
                    return Ok(());
                }
                let init = *attempt.init();
                if self.admit_sender_role(connection, &init, now, step, gate)? {
                    self.offer_admission(connection, Admission::Resume(attempt), step);
                }
                Ok(())
            }
            other => {
                self.action(other, Some(connection), now, step);
                Ok(())
            }
        }
    }

    fn admit_sender_role(
        &mut self,
        connection: ConnectionRef,
        init: &RegisterInit,
        now: UnixMillis,
        step: &mut RelayStep,
        gate: &mut impl RoleGate,
    ) -> Result<bool, Error> {
        let request = RoleRequest::Sender {
            mode: init.mode(),
            registration: init.registration(),
        };
        self.admit_role(connection, request, now, step, gate)?;
        Ok(self.declare_capacity(connection, init.receive_capacity(), now, step))
    }

    fn cancel_reservation(
        &mut self,
        id: crate::lifecycle::OperationId,
        now: UnixMillis,
        step: &mut RelayStep,
    ) {
        self.lifecycle_event(
            Event::Cancel {
                id,
                reason: Cancellation::Disconnected,
            },
            None,
            now,
            step,
        );
    }

    pub(super) fn declare_capacity(
        &mut self,
        connection: ConnectionRef,
        capacity: crate::flow::ReceiveCapacity,
        now: UnixMillis,
        step: &mut RelayStep,
    ) -> bool {
        let result = self
            .generations
            .update_ledger(
                connection,
                |ledger| ledger.declare_capacity(capacity, now),
                &mut self.observer,
            )
            .ok_or(Error::UnknownConnection)
            .and_then(|result| result.map_err(Error::Flow));
        self.apply_delivery_close(connection, now, step);
        if let Err(error) = result {
            self.trace(Some(connection), RelayDecision::Rejected(error), now);
            self.disconnect(connection, now, step);
            return false;
        }
        true
    }

    pub(super) fn close(&mut self, connection: ConnectionRef, step: &mut RelayStep) {
        self.close_with(connection, super::CloseMode::Immediate, step);
    }

    pub(super) fn close_after_settlement(
        &mut self,
        connection: ConnectionRef,
        step: &mut RelayStep,
    ) {
        self.close_with(connection, super::CloseMode::AfterSettlement, step);
    }

    fn close_with(
        &mut self,
        connection: ConnectionRef,
        mode: super::CloseMode,
        step: &mut RelayStep,
    ) {
        if self.generations.close(connection, mode) {
            step.outputs.push(Output::Close(connection));
        }
    }

    pub(super) fn disconnect(
        &mut self,
        connection: ConnectionRef,
        now: UnixMillis,
        step: &mut RelayStep,
    ) {
        let Some(entry) = self.generations.connection(&connection) else {
            return;
        };
        if entry.phase() == ConnectionPhase::Closing {
            return;
        }
        let reservation = entry.reservation();
        self.close(connection, step);
        if let Some(id) = reservation {
            self.lifecycle_event(
                Event::Cancel {
                    id,
                    reason: Cancellation::Disconnected,
                },
                None,
                now,
                step,
            );
        }
        self.lifecycle_event(Event::OwnerDisconnected(connection), None, now, step);
        let receivers: Vec<_> = self
            .sessions
            .entries()
            .values()
            .filter(|entry| entry.session.key().receiver() == connection)
            .map(|entry| entry.session.key())
            .collect();
        for key in receivers {
            self.session_event(
                key.wire_id(),
                SessionEvent::End {
                    session: key,
                    participant: connection,
                    reason: EndReason::ReceiverDisconnected,
                },
                now,
                step,
            );
        }
        self.trace(Some(connection), RelayDecision::Closing, now);
    }

    pub(super) fn detach(
        &mut self,
        connection: ConnectionRef,
        now: UnixMillis,
        step: &mut RelayStep,
    ) {
        // Record Disconnected only when an attached socket transitions out of
        // Generations, so idempotent or late host disconnects do not emit
        // phantom duplicate traces.
        let attached = self.generations.connection(&connection).is_some();
        self.disconnect(connection, now, step);
        self.generations.detach(connection);
        self.progress_retirements(now);
        if attached {
            self.trace(Some(connection), RelayDecision::Disconnected, now);
        }
    }

    pub(super) fn collect_ledger(&mut self, connection: ConnectionRef, now: UnixMillis) {
        if self.generation_quiescent(connection) && self.generations.collect(connection) {
            self.trace(Some(connection), RelayDecision::ResponsibilityReleased, now);
        }
    }

    pub(super) fn closed(
        &mut self,
        connection: ConnectionRef,
        now: UnixMillis,
        step: &mut RelayStep,
    ) {
        self.detach(connection, now, step);
        let affected = self
            .generations
            .release(connection, now, &mut self.observer);
        for key in affected {
            self.collect_session(key, now, step);
        }
        self.progress_retirements(now);
        self.trace(Some(connection), RelayDecision::Closed, now);
    }
}
