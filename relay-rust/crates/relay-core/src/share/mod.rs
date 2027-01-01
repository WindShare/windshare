//! Shared, no-I/O orchestration of one share. Hosts own sockets, payloads and
//! scheduling; this module owns cross-domain ordering and exact callback identity.
//!
//! `handle` emits storage/send/cleanup commands. Storage completions return as
//! inputs. `submit` is deliberately synchronous: revalidation, charging and host
//! handoff occur under the same exclusive borrow, without an await or cached grant.

mod admission;
pub use admission::{
    AllowAllRoles, AttemptLimiter, AttemptRate, HandshakeLimits, RoleDecision, RoleGate,
    RoleRequest,
};
mod connections;
mod deadlines;
mod delivery;
mod generations;
#[cfg(feature = "hibernation")]
mod hibernation;
mod lifecycle;
mod liveness;
mod restoration;
mod retirement;
use generations::{CloseMode, ConnectionPhase, Generations};
pub use generations::{ConnectionUsage, RetirementPolicy};
mod session_workflow;
mod sessions;
mod storage;
mod types;

#[cfg(test)]
#[path = "share_tests.rs"]
mod tests;

#[cfg(feature = "hibernation")]
pub use hibernation::{AttachmentBudget, ConnectionSnapshot, Hibernated};
pub use types::*;

use crate::{
    handshake::Admission,
    identifiers::RelaySessionId,
    lifecycle::{ConnectionRef, OperationId, Record, ShareLifecycle},
    observation::{Journal, Observation, Observer, RelayDecision},
    sessions::Session,
};
use alloc::collections::VecDeque;
use deadlines::Key;
use storage::Task;

// Work-ID exhaustion fences this runtime even when its stored ownership is valid.
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
enum RuntimeStatus {
    Running,
    ReloadRequired,
}

/// One owner of every control authority. Internal state machines remain independently testable.
#[derive(Debug)]
pub struct ShareRelay<O> {
    identity: Identity,
    limits: Limits,
    lifecycle: ShareLifecycle<Journal>,
    generations: Generations,
    sessions: sessions::Sessions,
    stored: Option<Record>,
    runtime: RuntimeStatus,
    last_work: u64,
    tasks: VecDeque<Task>,
    stop_barrier: Option<crate::lifecycle::StopWork>,
    observer: O,
}

impl<O: Observer> ShareRelay<O> {
    /// The caller injects time and serializes control inputs; no runtime is selected here.
    ///
    /// # Errors
    /// Refuses unknown participants, invalid capacity, stale routes and accounting violations.
    pub fn handle(&mut self, input: Input<'_>, now: crate::clock::UnixMillis) -> RelayStep {
        self.handle_with(input, now, &mut AllowAllRoles)
    }

    /// Processes one control or lifecycle input while consulting `gate`
    /// synchronously whenever a validated connection promotes out of control.
    pub fn handle_with(
        &mut self,
        input: Input<'_>,
        now: crate::clock::UnixMillis,
        gate: &mut impl RoleGate,
    ) -> RelayStep {
        let mut step = RelayStep::default();
        let connection = input.connection();
        // A termination must reach the lifecycle before a synthetic timer event.
        // Only an admitted handshake can produce that event and it checks its own expiry.
        let result = if self
            .lifecycle
            .deadline()
            .is_some_and(|deadline| now >= deadline)
            && self.is_termination_request(&input)
        {
            let result = self.apply(input, now, &mut step, gate);
            self.expire(now, &mut step);
            result
        } else {
            self.expire(now, &mut step);
            self.apply(input, now, &mut step, gate)
        };
        self.flush_lifecycle();
        self.progress_stop(now, &mut step);
        self.start_work(now, &mut step);
        step.deadline = self.deadline();
        // Effects discovered by expiration must never disappear behind a refused input.
        if let Err(error) = result {
            step.refusal = Some(error);
            self.trace(connection, RelayDecision::Rejected(error), now);
        }
        step
    }

    fn apply(
        &mut self,
        input: Input<'_>,
        now: crate::clock::UnixMillis,
        step: &mut RelayStep,
        gate: &mut impl RoleGate,
    ) -> Result<(), Error> {
        match input {
            Input::Connected(connection) => self.connect(connection, now, step),
            Input::Authorizing(request) => self.authorizing(request, now, step),
            Input::Register(authorization) => self.register(authorization, now, step, gate),
            Input::Unsupported(connection) => {
                if self.runtime == RuntimeStatus::ReloadRequired {
                    return Err(Error::Unavailable);
                }
                let Some(entry) = self.generations.connection(&connection) else {
                    return Err(Error::UnknownConnection);
                };
                if entry.phase() != ConnectionPhase::Closing {
                    Self::send(
                        step,
                        connection,
                        Control::Error(crate::error_frame::ErrorFrame::UnsupportedMode),
                    );
                    self.disconnect(connection, now, step);
                }
                Err(Error::Frame(crate::wire::FrameError::Header))
            }
            Input::Terminate {
                credential,
                stop_id,
            } => {
                self.lifecycle_event(
                    crate::lifecycle::Event::Terminate {
                        credential,
                        stop_id,
                    },
                    None,
                    now,
                    step,
                );
                Ok(())
            }
            Input::Control { connection, frame } => {
                self.control(connection, frame, now, step, gate)
            }
            Input::Challenge { request, seed } => {
                if request.incarnation != self.identity.incarnation {
                    return Err(Error::Unavailable);
                }
                self.challenge(request.connection, seed, now, step)
            }
            Input::Frame { source, header } => self.receive(source, header, now, step),
            Input::Admitted { sender, frame } => self.admit_session(sender, frame, now, step),
            Input::Cancel {
                participant,
                session,
            } => self.cancel_session(participant, session, now, step),
            Input::Grant { flow, credit } => self.grant(flow, credit, now, step),
            Input::Consumed {
                connection,
                session,
                total,
            } => self.feedback(connection, session, total, false, now, step),
            Input::Settled {
                connection,
                session,
                total,
            } => self.feedback(connection, session, total, true, now, step),
            Input::Discarded(flow) => self.discarded(flow, now, step),
            Input::Disconnected(connection) => {
                self.detach(connection, now, step);
                Ok(())
            }
            Input::Closed(connection) => {
                self.closed(connection, now, step);
                Ok(())
            }
            Input::Completed { id, result } => {
                self.complete(id, result, now, step);
                Ok(())
            }
            Input::Retry(id) => {
                self.retry(id, now, step);
                Ok(())
            }
            Input::Tick => Ok(()),
        }
    }

    pub fn deadline(&self) -> Option<crate::clock::UnixMillis> {
        self.next_deadline().map(|(at, _)| at)
    }

    pub const fn observer(&self) -> &O {
        &self.observer
    }

    /// Hosts may drain their observations after a transition has completed.
    pub const fn observer_mut(&mut self) -> &mut O {
        &mut self.observer
    }

    fn flush_lifecycle(&mut self) {
        for item in self.lifecycle.observer_mut().0.drain(..) {
            self.observer.observe(item);
        }
    }

    fn apply_delivery_close(
        &mut self,
        connection: ConnectionRef,
        now: crate::clock::UnixMillis,
        step: &mut RelayStep,
    ) {
        if self
            .generations
            .ledger(&connection)
            .is_some_and(|ledger| ledger.close_request().is_some())
            && !self.cleanup_deferred()
        {
            self.disconnect(connection, now, step);
        }
    }

    fn trace(
        &mut self,
        connection: Option<ConnectionRef>,
        decision: RelayDecision,
        at: crate::clock::UnixMillis,
    ) {
        self.observer.observe(Observation::Relay {
            at,
            relay: self.identity.relay,
            share: self.identity.share,
            incarnation: self.identity.incarnation,
            connection,
            decision,
        });
    }

    fn send(step: &mut RelayStep, connection: ConnectionRef, control: Control) {
        step.outputs.push(Output::Send {
            connection,
            control,
        });
    }

    // Each owner indexes its own deadlines. Comparing three heads preserves the
    // original time/key ordering without scanning connections or sessions.
    fn next_deadline(&self) -> Option<(crate::clock::UnixMillis, Key)> {
        [
            self.lifecycle.deadline().map(|at| (at, Key::Lifecycle)),
            self.generations.next_deadline(),
            self.sessions.next_deadline(),
        ]
        .into_iter()
        .flatten()
        .min()
    }

    fn expire(&mut self, now: crate::clock::UnixMillis, step: &mut RelayStep) {
        if self.lifecycle.stop_expired(now) {
            self.lifecycle_event(crate::lifecycle::Event::Tick, None, now, step);
        }
        while let Some((_, key)) = self.next_deadline().filter(|(at, _)| *at <= now) {
            match key {
                Key::Lifecycle => {}
                Key::Session(_) => {
                    let _ = self.sessions.expire(now);
                }
                _ => {
                    let _ = self.generations.expire(now);
                }
            }
            match key {
                Key::Lifecycle => {
                    self.lifecycle_event(crate::lifecycle::Event::Tick, None, now, step);
                }
                Key::Handshake(connection) => self.close_handshake(
                    connection,
                    crate::handshake::CloseReason::Expired,
                    now,
                    step,
                ),
                Key::Control(connection) => {
                    self.trace(Some(connection), RelayDecision::ControlExpired, now);
                    self.disconnect(connection, now, step);
                }
                Key::Liveness(connection) => self.expire_liveness(connection, now, step),
                Key::Session(id) => {
                    self.session_event(id, crate::sessions::Event::Tick, now, step);
                }
                Key::Ledger(connection) => {
                    let _ = self.generations.update_ledger(
                        connection,
                        |ledger| ledger.tick(now),
                        &mut self.observer,
                    );
                    self.apply_delivery_close(connection, now, step);
                }
            }
        }
    }
}
