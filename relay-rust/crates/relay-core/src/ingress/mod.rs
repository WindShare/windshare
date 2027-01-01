//! Shared wire classification; hosts keep payload ownership and policy I/O.
use crate::{
    access::RegistrationRequest,
    descriptor_upload::MAGIC as DESCRIPTOR_UPLOAD_MAGIC,
    flow::{DeliveryConsumed, SettlementAck},
    heartbeat::ConnectionProbe,
    join::JOIN_MAGIC,
    lifecycle::ConnectionRef,
    registration::{
        REGISTER_INIT_MAGIC, REGISTER_PROOF_MAGIC, RESUME_CREDENTIAL_MAGIC, RegisterInit,
    },
    sessions::{OpaqueHeader, SessionAdmitted},
    share::Input,
    stop::{STOP_INIT_MAGIC, STOP_PROOF_MAGIC},
};

/// Recognizing a header does not validate its layout, authority or protocol phase.
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum FrameKind {
    Opaque,
    RegisterInit,
    RegisterProof,
    ResumeCredential,
    DescriptorUpload,
    StopInit,
    StopProof,
    Join,
    SessionAdmitted,
    ConnectionProbe,
    DeliveryConsumed,
    SettlementAck,
    Unsupported,
}

impl FrameKind {
    pub const fn classify(bytes: &[u8]) -> Self {
        match bytes.first_chunk::<4>().copied() {
            Some(OpaqueHeader::MAGIC) => Self::Opaque,
            Some(REGISTER_INIT_MAGIC) => Self::RegisterInit,
            Some(REGISTER_PROOF_MAGIC) => Self::RegisterProof,
            Some(RESUME_CREDENTIAL_MAGIC) => Self::ResumeCredential,
            Some(DESCRIPTOR_UPLOAD_MAGIC) => Self::DescriptorUpload,
            Some(STOP_INIT_MAGIC) => Self::StopInit,
            Some(STOP_PROOF_MAGIC) => Self::StopProof,
            Some(JOIN_MAGIC) => Self::Join,
            Some(SessionAdmitted::MAGIC) => Self::SessionAdmitted,
            Some(ConnectionProbe::MAGIC) => Self::ConnectionProbe,
            Some(DeliveryConsumed::MAGIC) => Self::DeliveryConsumed,
            Some(SettlementAck::MAGIC) => Self::SettlementAck,
            _ => Self::Unsupported,
        }
    }
}

/// Policy resolution is required only for a validated fresh registration.
/// Malformed known frames still reach the engine's phase-specific validation.
#[derive(Debug)]
pub enum Control<'a> {
    /// Submit [`Input::Authorizing`] for this request before resolving host
    /// policy and feeding [`Input::Register`] to the engine.
    Authorize(RegistrationRequest),
    Ready(Input<'a>),
}

/// Intent precedes access policy, role admission and proof of ownership.
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum Operation {
    Register,
    Resume,
    Join,
    Stop,
}

pub struct Inspection<'a> {
    pub kind: FrameKind,
    pub operation: Option<Operation>,
    pub control: Control<'a>,
}

pub fn inspect(connection: ConnectionRef, frame: &[u8]) -> Inspection<'_> {
    let kind = FrameKind::classify(frame);
    let ready = Control::Ready(Input::Control { connection, frame });
    let (operation, control) = match kind {
        FrameKind::Opaque | FrameKind::Unsupported => {
            (None, Control::Ready(Input::Unsupported(connection)))
        }
        // Both modes share a header. Keep the mode even if the peer never
        // supplies the next credential or host policy refuses this frame.
        FrameKind::RegisterInit => match RegisterInit::decode(frame) {
            Ok(init) => RegistrationRequest::from_init(connection, init)
                .map_or((Some(Operation::Resume), ready), |request| {
                    (Some(Operation::Register), Control::Authorize(request))
                }),
            Err(_) => (None, ready),
        },
        FrameKind::Join => (Some(Operation::Join), ready),
        FrameKind::StopInit => (Some(Operation::Stop), ready),
        _ => (None, ready),
    };
    Inspection {
        kind,
        operation,
        control,
    }
}

#[cfg(test)]
#[path = "ingress_tests.rs"]
mod tests;
