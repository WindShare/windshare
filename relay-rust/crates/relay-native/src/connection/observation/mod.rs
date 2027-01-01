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
    sessions::RetirementReason,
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
    ControlExpired,
    OwnerReplaced,
    ShareStopped,
    InvalidControl,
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
