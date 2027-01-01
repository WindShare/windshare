//! Bounded metadata only. No payloads, close text, credentials or share identifiers.
mod counters;
mod fault;
mod report;
pub use counters::Counters;
pub(in crate::connection) use fault::Fault;
pub use report::Report;
pub(in crate::connection) use report::{Cleanup, PeerClose, Trigger};
pub use windshare_relay_core::ingress::Operation;

use windshare_relay_core::{
    error_frame::ErrorFrame,
    handshake::{CloseReason, ConnectionRole},
    lifecycle::{self, ConnectionRef, ObservedEvent, StopCleanup},
    sessions::{EndReason, RetirementReason},
};

#[derive(Debug, Default, PartialEq, Eq)]
pub enum Decision {
    #[default]
    Pending,
    Registered,
    Joined,
    Active,
    Stopped,
    Refused(ErrorFrame),
    RateLimited,
}

impl Decision {
    fn label(&self) -> &'static str {
        match self {
            Self::Pending => "undecided",
            Self::Registered => "registered",
            Self::Joined => "joined",
            Self::Active => "active",
            Self::Stopped => "stopped",
            Self::RateLimited => "rate_limited",
            Self::Refused(error) => match error {
                ErrorFrame::Malformed => "malformed",
                ErrorFrame::UnsupportedMode => "unsupported_mode",
                ErrorFrame::ShareIdCollision => "share_id_collision",
                ErrorFrame::AlreadyRegistered => "already_registered",
                ErrorFrame::ChallengeExpired => "challenge_expired",
                ErrorFrame::InvalidProof => "invalid_proof",
                ErrorFrame::DescriptorInvalid => "descriptor_invalid",
                ErrorFrame::NotFound => "not_found",
                ErrorFrame::Starting(_) => "starting",
                ErrorFrame::Admission(_) => "admission_refused",
                ErrorFrame::Stopped => "share_stopped",
                ErrorFrame::ResumeStale => "resume_stale",
                ErrorFrame::AccessDenied => "access_denied",
                ErrorFrame::AccessUnavailable(_) => "access_unavailable",
            },
        }
    }
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum ProtocolClose {
    Silent,
    Handshake(CloseReason),
    ActivationExpired,
    ControlExpired,
    OwnerReplaced,
    ShareStopped,
    InvalidControl,
}

impl ProtocolClose {
    pub fn from_lifecycle(value: &lifecycle::Observation) -> Option<(ConnectionRef, Self)> {
        use lifecycle::Decision as Action;
        match (value.event, value.decision) {
            // The reservation shares the handshake deadline. Expiring it first
            // removes the socket timer, so no HandshakeClosed event follows.
            (ObservedEvent::Deadline, Action::Released) => {
                Some((value.connection?, Self::Handshake(CloseReason::Expired)))
            }
            (ObservedEvent::Deadline, Action::Detached) => {
                Some((value.connection?, Self::ActivationExpired))
            }
            (_, Action::CommitOwnership { replaced: Some(id) }) => Some((id, Self::OwnerReplaced)),
            (
                _,
                Action::Stop {
                    cleanup: StopCleanup::Owner(id),
                    ..
                },
            ) => Some((id, Self::ShareStopped)),
            _ => None,
        }
    }
}

/// Owned by the share actor until the existing physical-release receipt.
#[derive(Default, Debug)]
pub struct Protocol {
    pub operation: Option<Operation>,
    pub role: Option<ConnectionRole>,
    pub decision: Decision,
    pub retirement: Option<RetirementReason>,
    pub active_disconnected: u64,
    pub close: Option<ProtocolClose>,
}

impl Protocol {
    fn receiver_departed(&self) -> bool {
        self.role == Some(ConnectionRole::Receiver)
            && self.decision == Decision::Active
            && self.retirement == Some(RetirementReason::Ended(EndReason::ReceiverDisconnected))
    }

    fn completed_stop(&self) -> bool {
        // A signed STOP on an absent route completes cleanup without a revocation receipt.
        self.operation == Some(Operation::Stop)
            && matches!(
                self.decision,
                Decision::Stopped | Decision::Refused(ErrorFrame::NotFound)
            )
    }

    fn operation(&self) -> Option<&'static str> {
        self.operation.map(|op| match op {
            Operation::Register => "register",
            Operation::Resume => "resume",
            Operation::Join => "join",
            Operation::Stop => "stop",
        })
    }

    fn role(&self) -> &'static str {
        match self.role {
            Some(ConnectionRole::Sender) => "sender",
            Some(ConnectionRole::Receiver) => "receiver",
            None => "control",
        }
    }
}
