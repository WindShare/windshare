//! Bounded metadata only. No payloads, close text, credentials or share identifiers.
mod counters;
mod report;
pub use counters::Counters;
pub use report::Report;
pub(in crate::connection) use report::{Cleanup, PeerClose, Trigger};

use windshare_relay_core::{
    error_frame::ErrorFrame,
    handshake::{CloseReason, ConnectionRole},
    ingress::FrameKind,
    sessions::RetirementReason,
};

/// The first operation describes intent, even if the role gate never ran.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Operation {
    Register,
    Resume,
    Join,
    Stop,
}

impl Operation {
    pub fn from_frame(kind: FrameKind) -> Option<Self> {
        match kind {
            FrameKind::RegisterInit => Some(Self::Register),
            FrameKind::Join => Some(Self::Join),
            FrameKind::StopInit => Some(Self::Stop),
            _ => None,
        }
    }

    fn label(self) -> &'static str {
        match self {
            Self::Register => "register",
            Self::Resume => "resume",
            Self::Join => "join",
            Self::Stop => "stop",
        }
    }
}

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
    fn role(&self) -> &'static str {
        match self.role {
            Some(ConnectionRole::Sender) => "sender",
            Some(ConnectionRole::Receiver) => "receiver",
            None => "control",
        }
    }
}
