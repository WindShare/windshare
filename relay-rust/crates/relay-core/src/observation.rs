//! One diagnostic boundary for both hosts, retaining each domain's precise events.

use crate::{clock::UnixMillis, flow, lifecycle, sessions};
use alloc::vec::Vec;

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum Observation {
    Lifecycle(lifecycle::Observation),
    Session(sessions::Observation),
    Delivery(flow::Observation),
    Relay {
        at: UnixMillis,
        relay: crate::identifiers::RelayIdentity,
        share: crate::identifiers::ShareId,
        incarnation: lifecycle::Incarnation,
        connection: Option<lifecycle::ConnectionRef>,
        decision: RelayDecision,
    },
}

/// Session-scoped ingress, retained in diagnostics after its routing record is gone.
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum SessionInputKind {
    Frame,
    Admission,
    Cancellation,
}

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum RelayDecision {
    Connected,
    Closing,
    Disconnected,
    Closed,
    ProbeAccepted {
        nonce: u64,
    },
    ProbeRejected {
        nonce: u64,
        last_nonce: u64,
    },
    ConnectionSilent {
        last_probe_nonce: u64,
        last_inbound: UnixMillis,
        deadline: UnixMillis,
    },
    ResponsibilityReleased,
    #[cfg(feature = "hibernation")]
    ResponsibilityRestored {
        communicating: bool,
        usage: flow::Usage,
    },
    StopAcknowledged {
        stop_id: crate::identifiers::StopId,
        unsettled_generations: usize,
    },
    ControlCapacity {
        usage: crate::share::ConnectionUsage,
    },
    HandshakeRateLimited,
    RegistrationAuthorized(crate::access::Attribution),
    RegistrationRefused(crate::error_frame::ErrorFrame),
    RoleCapacity {
        role: crate::handshake::ConnectionRole,
        usage: crate::share::ConnectionUsage,
    },
    SessionCapacity {
        active: usize,
        limit: usize,
    },
    OwnerFlowCapacity {
        owner: lifecycle::ConnectionRef,
        refusal: flow::Refusal,
    },
    RoleAdmitted(crate::handshake::ConnectionRole),
    CollectedSessionInput {
        session: crate::identifiers::RelaySessionId,
        kind: SessionInputKind,
    },
    StaleCompletion(crate::share::WorkId),
    StorageUncertain(crate::share::WorkId),
    WorkIssued(crate::share::WorkId),
    WorkCompleted {
        id: crate::share::WorkId,
        result: crate::share::WorkResult,
    },
    HandshakeClosed(crate::handshake::CloseReason),
    Restored {
        connections: usize,
        retained_generations: usize,
    },
    #[cfg(feature = "hibernation")]
    InvalidSnapshot,
    Rejected(crate::share::Error),
}

/// Synchronous sinks must not re-enter the relay. Payload bytes never enter this API.
pub trait Observer {
    fn observe(&mut self, observation: Observation);
}

impl Observer for () {
    fn observe(&mut self, _: Observation) {}
}

impl From<lifecycle::Observation> for Observation {
    fn from(value: lifecycle::Observation) -> Self {
        Self::Lifecycle(value)
    }
}
impl From<sessions::Observation> for Observation {
    fn from(value: sessions::Observation) -> Self {
        Self::Session(value)
    }
}
impl From<flow::Observation> for Observation {
    fn from(value: flow::Observation) -> Self {
        Self::Delivery(value)
    }
}

// A single transition can emit several domain decisions. Drain before executing
// its consequences, preserving order without a shared logger, lock or runtime.
#[derive(Debug, Default)]
pub(crate) struct Journal(pub Vec<Observation>);
impl Observer for Journal {
    fn observe(&mut self, observation: Observation) {
        self.0.push(observation);
    }
}
