use crate::{
    challenge::ChallengeSeed,
    clock::UnixMillis,
    error_frame::ErrorFrame,
    flow::{Counts, FlowKey, Grant, ReceivedFrame, SettlementNotice},
    identifiers::{RelaySessionId, ShareId},
    lifecycle::{ConnectionRef, Incarnation, OwnedRoute, Record},
    registration::Registered,
    sessions::{OpaqueHeader, SessionKey},
    stop::Stopped,
};
use alloc::boxed::Box;
use alloc::vec::Vec;

/// Platform capacity is supplied explicitly; the shared engine has no platform defaults.
#[derive(Clone, Copy, Debug)]
pub struct Limits {
    /// Sender slots (active owner plus bounded replacement/retiring overlap).
    pub senders: usize,
    /// Receiver slots, including generations still waiting for safe retirement.
    pub receivers: usize,
    /// Independent bounded ingress for first frames and authenticated STOP.
    pub handshakes: super::HandshakeLimits,
    /// Live/provisional sessions. Retired sessions cannot consume new admission.
    pub sessions: usize,
    /// All live and unsettled retired flows in each destination ledger.
    pub retained_flows_per_connection: usize,
    pub retirement: super::RetirementPolicy,
    pub delivery: crate::flow::Limits,
}

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum Error {
    Capacity,
    HandshakeRate,
    UnknownConnection,
    UnknownSession,
    Unavailable,
    SequenceExhausted,
    ProbeNonce,
    Configuration,
    Restore(crate::lifecycle::RestoreError),
    #[cfg(feature = "hibernation")]
    InvalidCheckpoint,
    #[cfg(feature = "hibernation")]
    CheckpointBusy,
    #[cfg(feature = "hibernation")]
    CheckpointCapacity,
    Flow(crate::flow::Refusal),
    Frame(crate::wire::FrameError),
    Forward(crate::sessions::ForwardRefusal),
    Session(crate::sessions::Refusal),
}

#[derive(Debug)]
pub enum Input<'a> {
    /// The host allocates a never-reused lifetime before accepting this socket.
    /// Hibernating hosts must persist their generation allocator independently.
    Connected(ConnectionRef),
    /// Records that a validated fresh registration is waiting on host policy
    /// resolution, rejecting concurrent frames on the same socket while
    /// keeping its original first-frame deadline.
    Authorizing(&'a crate::access::RegistrationRequest),
    /// Current host authorization bound to this exact fresh registration.
    /// Requires a prior successful [`Input::Authorizing`] for the same
    /// connection and [`RegistrationRequest`](crate::access::RegistrationRequest);
    /// otherwise a live connection is closed without an error frame with
    /// [`Error::Unavailable`] (or refused with [`Error::UnknownConnection`]
    /// if absent or expired).
    Register(crate::access::RegistrationAuthorization),
    /// A wire header outside the supported inbound protocol vocabulary.
    Unsupported(ConnectionRef),
    /// Host-authenticated administration is independent of sender signatures.
    Terminate {
        credential: [u8; 16],
        stop_id: crate::identifiers::StopId,
    },
    Control {
        connection: ConnectionRef,
        frame: &'a [u8],
    },
    Challenge {
        request: ChallengeRequest,
        seed: ChallengeSeed,
    },
    Frame {
        source: ConnectionRef,
        header: OpaqueHeader,
    },
    Admitted {
        sender: ConnectionRef,
        frame: crate::sessions::SessionAdmitted,
    },
    Cancel {
        participant: ConnectionRef,
        session: RelaySessionId,
    },
    Grant {
        flow: FlowKey,
        credit: Counts,
    },
    Consumed {
        connection: ConnectionRef,
        session: RelaySessionId,
        total: Counts,
    },
    Settled {
        connection: ConnectionRef,
        session: RelaySessionId,
        total: Counts,
    },
    /// Confirms this exact retired flow's unsubmitted queue is physically gone.
    /// This advances STOP's barrier without releasing submitted occupancy.
    Discarded(FlowKey),
    /// Communication ended; the generation's resource responsibility survives.
    Disconnected(ConnectionRef),
    /// Confirms this destination's application queues and transport buffers are
    /// released. Queues sourced here but targeting other connections still need
    /// their own Discarded receipts. A close API, socket disappearance or STOPPED
    /// is not evidence of release.
    Closed(ConnectionRef),
    Completed {
        id: WorkId,
        result: WorkResult,
    },
    Retry(WorkId),
    Tick,
}

impl Input<'_> {
    pub(super) const fn connection(&self) -> Option<ConnectionRef> {
        match self {
            Self::Connected(connection)
            | Self::Unsupported(connection)
            | Self::Control { connection, .. }
            | Self::Consumed { connection, .. }
            | Self::Settled { connection, .. }
            | Self::Disconnected(connection)
            | Self::Closed(connection) => Some(*connection),
            Self::Authorizing(request) => Some(request.connection()),
            Self::Register(authorization) => Some(authorization.connection()),
            Self::Challenge { request, .. } => Some(request.connection),
            Self::Frame { source, .. } => Some(*source),
            Self::Admitted { sender, .. } => Some(*sender),
            Self::Cancel { participant, .. } => Some(*participant),
            Self::Grant { flow, .. } | Self::Discarded(flow) => Some(flow.destination()),
            Self::Terminate { .. } | Self::Completed { .. } | Self::Retry(_) | Self::Tick => None,
        }
    }
}

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub struct ChallengeRequest {
    pub connection: ConnectionRef,
    pub(super) incarnation: Incarnation,
}

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub struct WorkId {
    pub(super) incarnation: Incarnation,
    pub(super) sequence: u64,
}

impl WorkId {
    pub const fn incarnation(self) -> Incarnation {
        self.incarnation
    }

    pub const fn sequence(self) -> u64 {
        self.sequence
    }
}

/// A single serialized storage obligation. The host reports evidence, not a decision.
#[derive(Clone, Debug, Eq, PartialEq)]
pub struct Work {
    pub id: WorkId,
    pub operation: Storage,
}

#[derive(Clone, Debug, Eq, PartialEq)]
pub enum Storage {
    /// Create this complete ownership with its authenticated descriptor only
    /// when absent. Replaying the exact row succeeds; other authority conflicts.
    Register {
        ownership: Box<OwnedRoute>,
        descriptor: Vec<u8>,
    },
    /// Replace only the exact expected record. An already-applied next record is
    /// complete; a different record must never be overwritten unconditionally.
    CompareExchange {
        expected: Option<Box<Record>>,
        next: Option<Box<Record>>,
    },
}

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum WorkResult {
    Complete,
    Uncertain,
}

#[derive(Debug)]
pub enum Output {
    ChallengeNeeded(ChallengeRequest),
    Send {
        connection: ConnectionRef,
        control: Control,
    },
    /// Metadata receipt only. Payload ownership never moves into the engine.
    Received(ReceivedFrame),
    /// Revisit this destination's windows after validated feedback releases capacity.
    /// This is a scheduling notification, never permission to send without a grant.
    DeliveryReady(ConnectionRef),
    /// Drop unsubmitted payloads, then report Discarded even if the socket is gone.
    Discard(FlowKey),
    /// Request transport closure. Report Disconnected when communication ends;
    /// report Closed only with independent evidence that all occupancy is released.
    Close(ConnectionRef),
    Work(Work),
    /// Retry this exact work with platform backoff; it is not automatically successful.
    Retry(WorkId),
    Reload,
}

#[derive(Clone, Debug, Eq, PartialEq)]
pub enum Control {
    Challenge(Vec<u8>),
    Error(ErrorFrame),
    Registered(Registered),
    Descriptor {
        session: SessionKey,
        record: Box<Record>,
    },
    Grant(Grant),
    /// Bypasses content credit and queued forwarding; hosts may coalesce to the newest nonce.
    ProbeAck(crate::heartbeat::ConnectionProbeAck),
    /// Shares the destination's ordered writer with submitted opaque frames.
    Settlement(SettlementNotice),
    Stopped(Stopped),
}

/// Outputs are ordered within a step. Independent connections may execute in parallel.
#[derive(Debug, Default)]
#[must_use = "execute every output and honor the deadline before the next input"]
pub struct RelayStep {
    pub outputs: Vec<Output>,
    pub deadline: Option<UnixMillis>,
    /// Invalid input or failed host work. Retired/collected session ingress is
    /// discarded successfully without a receipt, credit or liveness refresh.
    pub refusal: Option<Error>,
}

/// The synchronous handoff occurs while the whole relay remains exclusively borrowed.
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum Submission {
    Complete,
    Uncertain,
}

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub struct Identity {
    pub relay: crate::identifiers::RelayIdentity,
    pub share: ShareId,
    pub incarnation: Incarnation,
}
