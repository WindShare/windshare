use super::metrics::Metrics;
use crate::connection::observation::{Decision as Outcome, Operation, Protocol, ProtocolClose};
use crate::environment::Trace;
use std::collections::BTreeMap;
use windshare_relay_core::{
    error_frame::ErrorFrame,
    identifiers::ShareId,
    ingress::FrameKind,
    lifecycle::{self, ConnectionRef, ObservedEvent, Phase},
    observation::{Observation, Observer, RelayDecision},
    sessions::{Decision, EndReason, RetirementReason, SessionKey},
};

pub struct NodeTrace {
    metrics: Metrics,
    registration: Option<ShareId>,
    sessions: Vec<SessionKey>,
    connections: BTreeMap<ConnectionRef, Protocol>,
}

impl NodeTrace {
    pub const fn new(metrics: Metrics) -> Self {
        Self {
            metrics,
            registration: None,
            sessions: Vec::new(),
            connections: BTreeMap::new(),
        }
    }

    pub fn closed(&mut self, connection: ConnectionRef) -> Protocol {
        self.connections.remove(&connection).unwrap_or_default()
    }

    pub fn request(&mut self, connection: ConnectionRef, kind: FrameKind) {
        if let Some(operation) = Operation::from_frame(kind)
            && let Some(info) = self.connections.get_mut(&connection)
        {
            info.operation.get_or_insert(operation);
        }
    }

    pub fn refused(&mut self, connection: ConnectionRef, error: ErrorFrame) {
        if let Some(info) = self.connections.get_mut(&connection) {
            info.decision = Outcome::Refused(error);
        }
    }

    fn closing(&mut self, connection: ConnectionRef, reason: ProtocolClose) {
        if let Some(info) = self.connections.get_mut(&connection) {
            info.close.get_or_insert(reason);
        }
    }

    fn lifecycle(&mut self, value: &lifecycle::Observation) {
        if value.before != value.after || value.event == ObservedEvent::Restore {
            self.phase_changed(value.share, value.after);
        }
        match value.decision {
            lifecycle::Decision::CommitOwnership { replaced: Some(id) } => {
                self.closing(id, ProtocolClose::OwnerReplaced);
            }
            lifecycle::Decision::Stop {
                cleanup: lifecycle::StopCleanup::Owner(id),
                ..
            } => self.closing(id, ProtocolClose::ShareStopped),
            _ => {}
        }
        let totals = self.metrics.lifecycle();
        if matches!(value.event, ObservedEvent::CheckJoin | ObservedEvent::Join)
            && value.decision == lifecycle::Decision::Refused(lifecycle::Refusal::NotFound)
        {
            totals.join_not_found.increment();
        }
        if value.decision == lifecycle::Decision::Detached {
            totals.owner_detached.increment();
        }
        let Some(info) = value
            .connection
            .and_then(|id| self.connections.get_mut(&id))
        else {
            return;
        };
        if value.event == ObservedEvent::BeginResume {
            info.operation = Some(Operation::Resume);
        }
        match value.decision {
            lifecycle::Decision::Registered => {
                // An admitted challenge or a pending ownership write can still fail.
                if info.operation == Some(Operation::Resume) {
                    totals.owner_resumed.increment();
                }
                info.decision = Outcome::Registered;
            }
            lifecycle::Decision::Joined(_) => info.decision = Outcome::Joined,
            lifecycle::Decision::Stopped => info.decision = Outcome::Stopped,
            _ => {}
        }
    }

    fn relay(&mut self, connection: Option<ConnectionRef>, decision: RelayDecision) {
        if decision.is_admission_refusal() {
            self.metrics.admission_refused();
        }
        let Some(connection) = connection else { return };
        match decision {
            RelayDecision::Connected | RelayDecision::ControlCapacity { .. } => {
                self.connections.entry(connection).or_default();
            }
            RelayDecision::ConnectionSilent { .. } => {
                self.metrics.lifecycle().silent.increment();
                self.closing(connection, ProtocolClose::Silent);
            }
            RelayDecision::HandshakeClosed(reason) => {
                self.closing(connection, ProtocolClose::Handshake(reason));
            }
            RelayDecision::ControlExpired => {
                self.closing(connection, ProtocolClose::ControlExpired);
            }
            RelayDecision::Rejected(
                windshare_relay_core::share::Error::Frame(_)
                | windshare_relay_core::share::Error::ProbeNonce,
            ) => self.closing(connection, ProtocolClose::InvalidControl),
            RelayDecision::RoleAdmitted(role) => {
                if let Some(info) = self.connections.get_mut(&connection) {
                    info.role = Some(role);
                }
            }
            RelayDecision::HandshakeRateLimited => {
                self.connections.entry(connection).or_default().decision = Outcome::RateLimited;
            }
            _ => {}
        }
    }

    fn retire_registration(&mut self) {
        if let Some(share) = self.registration.take() {
            self.metrics.registrations().remove(share);
        }
    }

    fn phase_changed(&mut self, share: ShareId, phase: Phase) {
        match phase {
            Phase::Published => {
                self.metrics.registrations().publish(share);
                self.registration = Some(share);
            }
            Phase::Grace | Phase::Activating => {
                if let Some(registered) = self.registration {
                    self.metrics.registrations().suspend(registered);
                }
            }
            Phase::Vacant | Phase::Stopping | Phase::Stopped => self.retire_registration(),
            Phase::Reserved => {}
        }
    }

    fn activate(&mut self, key: SessionKey) {
        if self.sessions.contains(&key) {
            return;
        }
        self.metrics.begin(key);
        if let Some(info) = self.connections.get_mut(&key.receiver()) {
            info.decision = Outcome::Active;
        }
        if self.sessions.is_empty() {
            self.metrics.registrations().activate(key.share());
        }
        self.sessions.push(key);
    }

    fn retire(&mut self, key: SessionKey, reason: RetirementReason) {
        if let Some(info) = self.connections.get_mut(&key.receiver()) {
            info.retirement = Some(reason);
        }
        // A JOIN that never reached sender confirmation can also retire.
        let Some(index) = self.sessions.iter().position(|session| *session == key) else {
            return;
        };
        self.sessions.swap_remove(index);
        // Only the lost participant owns the interruption. Retiring a sender
        // can affect many receivers, whose later socket closes do not count again.
        let lost = match reason {
            RetirementReason::OwnerDisconnected => Some(key.sender()),
            RetirementReason::Ended(EndReason::ReceiverDisconnected) => Some(key.receiver()),
            _ => None,
        };
        if let Some(id) = lost {
            self.metrics.lifecycle().active_disconnected.increment();
            if let Some(info) = self.connections.get_mut(&id) {
                info.active_disconnected += 1;
            }
        }
        self.metrics.end(key);
        if self.sessions.is_empty() {
            self.metrics.registrations().last_session_ended(key.share());
        }
    }
}

impl Observer for NodeTrace {
    fn observe(&mut self, observation: Observation) {
        match observation {
            Observation::Lifecycle(value) => self.lifecycle(&value),
            Observation::Session(value) => match value.decision {
                Decision::Active => self.activate(value.session),
                Decision::Retired(reason) => self.retire(value.session, reason),
                _ => {}
            },
            Observation::Relay {
                connection,
                decision,
                ..
            } => self.relay(connection, decision),
            Observation::Delivery(value)
                if matches!(
                    value.decision,
                    windshare_relay_core::flow::Decision::Refused(_)
                ) =>
            {
                self.metrics.queue_refused();
            }
            Observation::Delivery(_) => {}
        }
        Trace.observe(observation);
    }
}

impl Drop for NodeTrace {
    fn drop(&mut self) {
        self.retire_registration();
        for key in self.sessions.drain(..) {
            self.metrics.end(key);
        }
    }
}

#[cfg(test)]
#[path = "trace_tests.rs"]
mod tests;
