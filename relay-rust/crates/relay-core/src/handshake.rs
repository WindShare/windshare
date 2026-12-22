//! Per-connection control handshake: from a connection's first frame to the
//! authority, refusal or close that ends its control phase.
//!
//! Every sender proof answers a challenge issued on the same connection, and
//! no proof frame names its challenge, so the handshake owns its single
//! outstanding challenge by value. Outstanding challenges are then bounded by
//! admitted connections and live beside their socket; a process-wide ledger
//! would be redundant natively and cannot exist across Cloudflare's per-share
//! objects.
//!
//! The handshake performs no I/O. Hosts feed it frames and the time, carry
//! out each [`Step`], and answer [`Step::RequestAdmission`] from their share
//! lifecycle before a challenge is spent.

use core::{mem, time::Duration};

use crate::{
    authentication::AuthenticationError,
    challenge::{Challenge, ChallengePurpose, ChallengeSeed},
    clock::UnixMillis,
    descriptor_upload::{DescriptorDigestMismatch, DescriptorUpload},
    error_frame::ErrorFrame,
    identifiers::RelayIdentity,
    ingress::FrameKind,
    join::{Join, JoinRequest},
    lifecycle::{ConnectionRef, OperationId, Publication, Reservation, ResumeAttempt, Resumption},
    registration::{
        FreshRegistration, RegisterInit, RegisterProof, RegistrationAuthority, RegistrationMode,
        ResumeCredential, authenticate_registration,
    },
    stop::{StopAuthority, StopInit, StopProof, authenticate_stop},
    wire::FrameError,
};

/// How long a new connection may stay silent before naming its role.
const FIRST_FRAME_TIMEOUT: Duration = Duration::from_secs(10);

/// How long a registration may take from `REGISTER_INIT` until it can be
/// published. Short because an admitted registration reserves its route,
/// which holds back receiver joins and competing registrations.
const REGISTRATION_TIMEOUT: Duration = Duration::from_secs(5);

/// How long a STOP may take from `STOP_INIT` until its proof arrives. A STOP
/// reserves nothing before it authenticates, so it keeps the connection's full
/// first-frame budget for a sender shutting down on a congested uplink.
const STOP_TIMEOUT: Duration = Duration::from_secs(10);

/// Long-lived share connection role reserved once lifecycle admits a sender or receiver.
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum ConnectionRole {
    Sender,
    Receiver,
}

#[derive(Debug)]
enum Initiation {
    Register(RegisterInit),
    Join(Join),
    Stop(StopInit),
}

impl Initiation {
    fn decode(frame: &[u8]) -> Result<Self, FrameError> {
        match FrameKind::classify(frame) {
            FrameKind::RegisterInit => RegisterInit::decode(frame).map(Self::Register),
            FrameKind::Join => Join::decode(frame).map(Self::Join),
            FrameKind::StopInit => StopInit::decode(frame).map(Self::Stop),
            _ => Err(FrameError::Header),
        }
    }
}

/// What the handshake is waiting for, as structured traces label it.
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum Phase {
    /// The connection has not yet named its role.
    AwaitingFirstFrame,
    /// A fresh registration waits on asynchronous host policy resolution.
    AwaitingAuthorization,
    /// A resume waits for the token its registration committed.
    AwaitingResumeCredential,
    /// The host's share lifecycle decides whether to spend a challenge.
    AwaitingAdmission,
    /// A registration or resume waits for the proof answering its challenge.
    AwaitingRegistrationProof,
    /// An authenticated fresh registration waits for its committed descriptor.
    AwaitingDescriptor,
    /// A STOP waits for the proof answering its challenge.
    AwaitingStopProof,
    /// The handshake ended and accepts no further input.
    Finished,
}

/// An operation the host's share lifecycle must admit before the handshake
/// issues its challenge.
///
/// Admission comes first so a share that cannot take the operation, such as
/// an occupied route or a stopped instance, refuses without spending one.
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum AdmissionRequest {
    /// A fresh registration, or a resume whose token matches its commitment.
    Registration(RegisterInit),
    /// A STOP addressed to this relay.
    Stop(StopInit),
}

/// The share authority's decision for the exact admission request.
///
/// Fresh registration and RESUME consume lifecycle admission. STOP authenticates
/// independently so only a verified sender learns that a route is absent.
#[derive(Debug, Eq, PartialEq)]
pub enum Admission {
    /// Consume the share's reservation for this connection and deadline.
    Fresh(Reservation),
    /// Consume the share's resume attempt for this connection and deadline.
    Resume(ResumeAttempt),
    /// The host admitted a stop handshake before its sender proof.
    Stop,
}

/// Authority or intent a completed handshake hands to the host.
#[derive(Debug, Eq, PartialEq)]
pub enum Outcome<'f> {
    /// A fresh registration proved sender authority and uploaded the
    /// descriptor it committed; the bytes borrow the upload frame.
    Publish(Publication<'f>),
    /// A resume proved sender authority over the ownership its attempt bound.
    Resume(Resumption),
    /// A STOP proved sender authority to retire its share instance.
    Stop(StopAuthority),
    /// A receiver asked to join a share, which needs no sender authority.
    Join(JoinRequest),
}

/// Why a handshake closes its connection without replying.
///
/// Peers learn only that the connection closed, so the variants serve traces
/// and never become a key-, challenge- or route-validity oracle.
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum CloseReason {
    /// The phase deadline passed before the peer or the host acted.
    Expired,
    /// The frame does not decode as the frame this phase expects.
    Malformed(FrameError),
    /// A frame arrived while the handshake accepts none.
    UnexpectedFrame,
    /// The host admitted an operation the handshake was not waiting on.
    NoPendingAdmission,
    /// The host's grant names another role, registration, relay, connection or deadline.
    AdmissionMismatch,
    /// A STOP named another relay, so it never spends a challenge.
    MisaddressedStop,
    /// The sender proof did not grant authority.
    Unauthenticated(AuthenticationError),
    /// The uploaded descriptor is not the one the registration committed.
    DescriptorMismatch,
}

impl From<FrameError> for CloseReason {
    fn from(error: FrameError) -> Self {
        Self::Malformed(error)
    }
}

impl From<AuthenticationError> for CloseReason {
    fn from(error: AuthenticationError) -> Self {
        Self::Unauthenticated(error)
    }
}

impl From<DescriptorDigestMismatch> for CloseReason {
    fn from(_: DescriptorDigestMismatch) -> Self {
        Self::DescriptorMismatch
    }
}

/// The action a host takes next after receiving a peer frame.
#[derive(Debug, Eq, PartialEq)]
#[must_use = "every step names an action the host must carry out"]
pub enum Step<'f> {
    /// Wait for the peer's next frame.
    AwaitFrame,
    /// Ask the share lifecycle to admit this operation, then either call
    /// [`ControlHandshake::admit`] or send the lifecycle's refusal and close.
    RequestAdmission(AdmissionRequest),
    /// The handshake succeeded; the connection continues with this outcome.
    Complete(Outcome<'f>),
    /// Send this refusal, then close.
    Refuse(ErrorFrame),
    /// Close without replying.
    Close(CloseReason),
}

/// The action a host takes after admitting a handshake operation.
#[derive(Debug, Eq, PartialEq)]
#[must_use = "every challenge step names an action the host must carry out"]
pub enum ChallengeStep {
    /// Send this `CHALLENGE` frame and wait for the proof.
    SendChallenge([u8; Challenge::ENCODED_BYTES]),
    /// Close without replying.
    Close(CloseReason),
}

/// One connection's control phase, from its first frame to its outcome.
#[derive(Debug)]
pub struct ControlHandshake {
    relay: RelayIdentity,
    connection: ConnectionRef,
    progress: Progress,
}

#[derive(Debug)]
#[expect(
    clippy::large_enum_variant,
    reason = "a pending handshake owns bounded metadata without requiring an allocator"
)]
enum Progress {
    Pending {
        awaiting: Awaiting,
        deadline: UnixMillis,
    },
    Finished,
}

/// The input a pending handshake waits for, with everything it carried so far.
#[derive(Debug)]
enum Awaiting {
    FirstFrame,
    Authorization(RegisterInit),
    ResumeCredential(RegisterInit),
    Admission(AdmissionRequest),
    RegistrationProof {
        admission: RegistrationAdmission,
        challenge: Challenge,
    },
    Descriptor {
        registration: FreshRegistration,
        id: OperationId,
    },
    StopProof {
        init: StopInit,
        challenge: Challenge,
    },
}

#[derive(Debug)]
enum RegistrationAdmission {
    Fresh(Reservation),
    Resume(ResumeAttempt),
}

impl RegistrationAdmission {
    const fn init(&self) -> RegisterInit {
        match self {
            Self::Fresh(reservation) => *reservation.init(),
            Self::Resume(attempt) => *attempt.init(),
        }
    }
}

impl ControlHandshake {
    /// Starts the handshake of a connection `relay` accepted at `now`.
    pub fn open(relay: RelayIdentity, connection: ConnectionRef, now: UnixMillis) -> Self {
        Self {
            relay,
            connection,
            progress: Progress::Pending {
                awaiting: Awaiting::FirstFrame,
                deadline: now.saturating_add(FIRST_FRAME_TIMEOUT),
            },
        }
    }

    /// Returns what the handshake is waiting for.
    pub const fn phase(&self) -> Phase {
        let Progress::Pending { awaiting, .. } = &self.progress else {
            return Phase::Finished;
        };
        match awaiting {
            Awaiting::FirstFrame => Phase::AwaitingFirstFrame,
            Awaiting::Authorization(_) => Phase::AwaitingAuthorization,
            Awaiting::ResumeCredential(_) => Phase::AwaitingResumeCredential,
            Awaiting::Admission(_) => Phase::AwaitingAdmission,
            Awaiting::RegistrationProof { .. } => Phase::AwaitingRegistrationProof,
            Awaiting::Descriptor { .. } => Phase::AwaitingDescriptor,
            Awaiting::StopProof { .. } => Phase::AwaitingStopProof,
        }
    }

    /// Returns the absolute instant at which the current phase expires, or
    /// `None` once the handshake finished.
    pub const fn deadline(&self) -> Option<UnixMillis> {
        match &self.progress {
            Progress::Pending { deadline, .. } => Some(*deadline),
            Progress::Finished => None,
        }
    }

    /// Ends the handshake if its deadline has passed at `now`, and reports
    /// whether it did so; the host then closes the connection.
    ///
    /// Hosts call this from their timer or alarm. [`Self::receive`] and
    /// [`Self::admit`] check the deadline themselves, so a host that wakes late
    /// never acts on an expired phase.
    pub fn expire(&mut self, now: UnixMillis) -> bool {
        match self.progress {
            Progress::Pending { deadline, .. } if now >= deadline => {
                self.progress = Progress::Finished;
                true
            }
            _ => false,
        }
    }

    /// Records that a validated fresh registration frame is waiting on host
    /// policy resolution while keeping the original first-frame deadline.
    ///
    /// # Errors
    /// Returns [`CloseReason::Expired`] once the first-frame deadline has
    /// passed, or [`CloseReason::UnexpectedFrame`] if the handshake is no
    /// longer waiting for its first frame or `init` is not fresh.
    pub fn begin_authorization(
        &mut self,
        init: RegisterInit,
        now: UnixMillis,
    ) -> Result<(), CloseReason> {
        let (awaiting, deadline) = self.take_pending(now, CloseReason::UnexpectedFrame)?;
        if !matches!(awaiting, Awaiting::FirstFrame) || init.mode() != RegistrationMode::Fresh {
            return Err(CloseReason::UnexpectedFrame);
        }
        self.continue_with(Awaiting::Authorization(init), deadline);
        Ok(())
    }

    /// Advances a validated fresh registration once host policy has resolved,
    /// accepting either synchronous first-frame admission or the matching
    /// in-flight authorization.
    pub fn receive_registration(&mut self, init: RegisterInit, now: UnixMillis) -> Step<'static> {
        let (awaiting, _) = match self.take_pending(now, CloseReason::UnexpectedFrame) {
            Ok(pending) => pending,
            Err(reason) => return Step::Close(reason),
        };
        if init.mode() != RegistrationMode::Fresh {
            return Step::Close(CloseReason::UnexpectedFrame);
        }
        match awaiting {
            Awaiting::FirstFrame => self.registration(init, now),
            Awaiting::Authorization(expected) if expected == init => self.registration(init, now),
            _ => Step::Close(CloseReason::UnexpectedFrame),
        }
    }

    /// Consumes one frame the peer sent, observed at `now`.
    ///
    /// Any frame other than the one the current phase expects ends the
    /// handshake, so a peer can never skip, reorder or repeat a step.
    pub fn receive<'f>(&mut self, frame: &'f [u8], now: UnixMillis) -> Step<'f> {
        let (awaiting, deadline) = match self.take_pending(now, CloseReason::UnexpectedFrame) {
            Ok(pending) => pending,
            Err(reason) => return Step::Close(reason),
        };
        let step = match awaiting {
            Awaiting::FirstFrame => self.first_frame(frame, now),
            Awaiting::Authorization(_) | Awaiting::Admission(_) => {
                Err(CloseReason::UnexpectedFrame)
            }
            Awaiting::ResumeCredential(init) => self.resume_credential(init, frame, deadline),
            Awaiting::RegistrationProof {
                admission,
                challenge,
            } => self.registration_proof(admission, challenge, frame, deadline, now),
            Awaiting::Descriptor { registration, id } => {
                Self::descriptor(registration, id, deadline, frame)
            }
            Awaiting::StopProof { init, challenge } => self.stop_proof(init, challenge, frame, now),
        };
        step.unwrap_or_else(Step::Close)
    }

    /// Issues the challenge for the operation the host's lifecycle admitted.
    ///
    /// The host draws `seed` from a cryptographic random source. Admission
    /// counts against the phase deadline, so a slow lifecycle decision cannot
    /// extend the handshake.
    pub fn admit(
        &mut self,
        admission: Admission,
        seed: ChallengeSeed,
        now: UnixMillis,
    ) -> ChallengeStep {
        let (awaiting, deadline) = match self.take_pending(now, CloseReason::NoPendingAdmission) {
            Ok(pending) => pending,
            Err(reason) => return ChallengeStep::Close(reason),
        };
        let Awaiting::Admission(request) = awaiting else {
            return ChallengeStep::Close(CloseReason::NoPendingAdmission);
        };
        let (awaiting, challenge) = match (request, admission) {
            (AdmissionRequest::Registration(init), Admission::Fresh(reservation))
                if init.mode() == RegistrationMode::Fresh
                    && reservation.init() == &init
                    && reservation.id().relay() == self.relay
                    && reservation.id().connection() == self.connection
                    && reservation.deadline() == deadline =>
            {
                let challenge = Challenge::issue(ChallengePurpose::Register, seed, deadline);
                let encoded = challenge.encode();
                (
                    Awaiting::RegistrationProof {
                        admission: RegistrationAdmission::Fresh(reservation),
                        challenge,
                    },
                    encoded,
                )
            }
            (AdmissionRequest::Registration(init), Admission::Resume(attempt))
                if init.mode() == RegistrationMode::Resume
                    && attempt.init() == &init
                    && attempt.id().relay() == self.relay
                    && attempt.id().connection() == self.connection
                    && attempt.deadline() == deadline =>
            {
                let challenge = Challenge::issue(ChallengePurpose::Resume, seed, deadline);
                let encoded = challenge.encode();
                (
                    Awaiting::RegistrationProof {
                        admission: RegistrationAdmission::Resume(attempt),
                        challenge,
                    },
                    encoded,
                )
            }
            (AdmissionRequest::Stop(init), Admission::Stop) => {
                let challenge = Challenge::issue(ChallengePurpose::Stop, seed, deadline);
                let encoded = challenge.encode();
                (Awaiting::StopProof { init, challenge }, encoded)
            }
            _ => return ChallengeStep::Close(CloseReason::AdmissionMismatch),
        };
        self.continue_with(awaiting, deadline);
        ChallengeStep::SendChallenge(challenge)
    }

    /// Takes the pending input and leaves the handshake finished, so any path
    /// that does not install a successor fails closed.
    fn take_pending(
        &mut self,
        now: UnixMillis,
        when_finished: CloseReason,
    ) -> Result<(Awaiting, UnixMillis), CloseReason> {
        match mem::replace(&mut self.progress, Progress::Finished) {
            Progress::Finished => Err(when_finished),
            Progress::Pending { deadline, .. } if now >= deadline => Err(CloseReason::Expired),
            Progress::Pending { awaiting, deadline } => Ok((awaiting, deadline)),
        }
    }

    const fn continue_with(&mut self, awaiting: Awaiting, deadline: UnixMillis) {
        self.progress = Progress::Pending { awaiting, deadline };
    }

    const fn request_admission(
        &mut self,
        request: AdmissionRequest,
        deadline: UnixMillis,
    ) -> Step<'static> {
        self.continue_with(Awaiting::Admission(request), deadline);
        Step::RequestAdmission(request)
    }

    fn first_frame<'f>(
        &mut self,
        frame: &'f [u8],
        now: UnixMillis,
    ) -> Result<Step<'f>, CloseReason> {
        match Initiation::decode(frame)? {
            Initiation::Register(init) => Ok(self.registration(init, now)),
            Initiation::Stop(init) => self.stop(init, now),
            Initiation::Join(join) => Ok(Step::Complete(Outcome::Join(JoinRequest::new(
                self.relay,
                self.connection,
                join.share_id(),
                join.receive_capacity(),
                now,
            )))),
        }
    }

    fn registration(&mut self, init: RegisterInit, now: UnixMillis) -> Step<'static> {
        let deadline = now.saturating_add(REGISTRATION_TIMEOUT);
        match init.mode() {
            RegistrationMode::Fresh => {
                self.request_admission(AdmissionRequest::Registration(init), deadline)
            }
            RegistrationMode::Resume => {
                self.continue_with(Awaiting::ResumeCredential(init), deadline);
                Step::AwaitFrame
            }
        }
    }

    fn stop(&mut self, init: StopInit, now: UnixMillis) -> Result<Step<'static>, CloseReason> {
        // Authentication checks the relay again; refusing here first keeps a
        // misaddressed STOP from reaching admission or spending a challenge.
        if init.relay() != self.relay {
            return Err(CloseReason::MisaddressedStop);
        }
        let deadline = now.saturating_add(STOP_TIMEOUT);
        Ok(self.request_admission(AdmissionRequest::Stop(init), deadline))
    }

    fn resume_credential(
        &mut self,
        init: RegisterInit,
        frame: &[u8],
        deadline: UnixMillis,
    ) -> Result<Step<'static>, CloseReason> {
        let credential = ResumeCredential::decode(frame)?;
        // Both values come from this unauthenticated peer, so neither a
        // variable-time comparison nor the explicit refusal reveals anything
        // it did not send; no challenge has been spent yet.
        if credential.token().hash() != init.registration().resume_token_hash() {
            return Ok(Step::Refuse(ErrorFrame::InvalidProof));
        }
        Ok(self.request_admission(AdmissionRequest::Registration(init), deadline))
    }

    fn registration_proof(
        &mut self,
        admission: RegistrationAdmission,
        challenge: Challenge,
        frame: &[u8],
        deadline: UnixMillis,
        now: UnixMillis,
    ) -> Result<Step<'static>, CloseReason> {
        let proof = RegisterProof::decode(frame)?;
        let authority =
            authenticate_registration(admission.init(), challenge, &self.relay, &proof, now)?;
        match (admission, authority) {
            (
                RegistrationAdmission::Fresh(reservation),
                RegistrationAuthority::Fresh(registration),
            ) => {
                self.continue_with(
                    Awaiting::Descriptor {
                        registration,
                        id: reservation.id(),
                    },
                    deadline,
                );
                Ok(Step::AwaitFrame)
            }
            (RegistrationAdmission::Resume(attempt), RegistrationAuthority::Resume(authority)) => {
                Ok(Step::Complete(Outcome::Resume(Resumption::new(
                    attempt, authority,
                ))))
            }
            _ => Err(CloseReason::AdmissionMismatch),
        }
    }

    fn descriptor(
        registration: FreshRegistration,
        id: OperationId,
        deadline: UnixMillis,
        frame: &[u8],
    ) -> Result<Step<'_>, CloseReason> {
        let descriptor = registration.authorize_descriptor(DescriptorUpload::decode(frame)?)?;
        Ok(Step::Complete(Outcome::Publish(Publication::new(
            id, deadline, descriptor,
        ))))
    }

    fn stop_proof(
        &self,
        init: StopInit,
        challenge: Challenge,
        frame: &[u8],
        now: UnixMillis,
    ) -> Result<Step<'static>, CloseReason> {
        let proof = StopProof::decode(frame)?;
        let authority = authenticate_stop(init, challenge, &self.relay, &proof, now)?;
        Ok(Step::Complete(Outcome::Stop(authority)))
    }
}

#[cfg(test)]
#[path = "handshake_tests.rs"]
mod tests;
