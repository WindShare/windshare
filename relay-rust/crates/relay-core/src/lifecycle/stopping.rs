//! Irreversible STOP transactions, independent of submitted delivery settlement.

use crate::{
    clock::UnixMillis,
    identifiers::{ShareInstance, ShareRoute, StopId},
    registration::Registration,
    stop::{StopAuthority, StopInit, Stopped},
};

use super::{
    Action, ConnectionRef, Observer, OperationId, Record, Refusal, STOP_RETENTION, ShareLifecycle,
    State, StoppedShare,
};

/// Exact authority fenced by STOP. Cleanup must never resolve a newer
/// connection by slot ID or remove the share's stop evidence.
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum StopCleanup {
    /// No current registration authority, including a grace already detached.
    /// Older delivery generations can still have queues and unsettled occupancy.
    None,
    /// An unauthenticated handshake and its exact connection resources.
    Reservation(OperationId),
    /// The published owner's exact connection lifetime and its relay sessions.
    Owner(ConnectionRef),
}

impl StopCleanup {
    pub(super) const fn operation(self) -> Option<OperationId> {
        match self {
            Self::Reservation(id) => Some(id),
            Self::None | Self::Owner(_) => None,
        }
    }
}

/// Identity shared by an unfinished transaction and its final receipt.
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub(super) struct StopFact {
    pub(super) route: ShareRoute,
    pub(super) share_instance: ShareInstance,
    pub(super) stop_id: StopId,
}

/// The revocation barrier must survive restart until cleanup succeeds.
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub struct PendingStop {
    pub(super) origin: StopOrigin,
    pub(super) id: OperationId,
    pub(super) fact: StopFact,
    pub(super) cleanup: StopCleanup,
}

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub(super) enum StopOrigin {
    Sender,
    Administrator,
}

impl PendingStop {
    pub(super) fn new(id: OperationId, fact: StopFact, cleanup: StopCleanup) -> Self {
        debug_assert_eq!(id.share(), fact.route.share_id());
        Self {
            origin: StopOrigin::Sender,
            id,
            fact,
            cleanup,
        }
    }

    /// Actor-issued transaction identity and the requesting connection lifetime.
    pub const fn id(self) -> OperationId {
        self.id
    }

    /// Authority whose retirement must be confirmed before STOPPED.
    /// This does not require release of submitted transport buffers.
    pub const fn cleanup(self) -> StopCleanup {
        self.cleanup
    }

    /// The record stored before participant cleanup, retained on any failure.
    pub const fn record(self) -> Record {
        Record::Stopping(self)
    }
}

/// A single immutable write, including the original retention deadline.
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub struct StopCommit {
    pending: PendingStop,
    expires_at: UnixMillis,
}

impl StopCommit {
    pub(super) fn new(pending: PendingStop, now: UnixMillis) -> Self {
        Self {
            pending,
            expires_at: now.saturating_add(STOP_RETENTION),
        }
    }

    /// Retries must write these exact bytes even after the deadline.
    pub const fn stopped(self) -> StoppedShare {
        StoppedShare {
            relay: self.pending.id.relay(),
            fact: self.pending.fact,
            expires_at: self.expires_at,
        }
    }
}

/// Phase identity carried through asynchronous host work and observations.
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum StopStep {
    /// Durably establish the stop fact and its cleanup obligation.
    Persist,
    /// Confirm revoked authority, discarded queues and quiescent publication writes.
    Retire,
    /// Durably record that the revocation barrier is complete, not settlement.
    Commit,
}

/// One idempotent host obligation in an irreversible STOP.
///
/// Hosts serialize durable record changes per share.
/// Registration is conditional on absence; replacement and expiry require
/// the exact prior record. A late expiry cannot delete a newer publication.
///
/// Every step is idempotent. Failure or an ambiguous result is retried with the
/// same identity, with host backoff; it never returns the share to service.
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum StopWork {
    /// Immediately hide the route and revoke its routing authority. Atomically
    /// replace its record with `pending.record()`, preserving the exact cleanup
    /// obligation. Do not downgrade an identical final stopped record.
    Persist(PendingStop),
    /// Retire `pending.cleanup()` and all old relay authority, discard unsubmitted
    /// queues (including detached generations), and quiesce publication work.
    /// Submitted occupancy remains charged in independent delivery ledgers;
    /// neither connection closure nor settlement is required to finish this step.
    /// Keep stop evidence throughout cleanup.
    Retire(PendingStop),
    /// Replace only this pending record with `commit.stopped().record()`.
    /// An identical final record also confirms completion. Only confirmed
    /// completion of this step authorizes STOPPED.
    Commit(StopCommit),
}

impl StopWork {
    /// The durable transaction this step belongs to.
    pub const fn pending(self) -> PendingStop {
        match self {
            Self::Persist(pending) | Self::Retire(pending) => pending,
            Self::Commit(commit) => commit.pending,
        }
    }

    /// The phase whose completion a callback reports.
    pub const fn step(self) -> StopStep {
        match self {
            Self::Persist(_) => StopStep::Persist,
            Self::Retire(_) => StopStep::Retire,
            Self::Commit(_) => StopStep::Commit,
        }
    }
}

/// Evidence for one STOP step, not for the whole transaction.
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum StopResult {
    /// The requested durable write or revocation barrier completed.
    Complete,
    /// Failed or ambiguous work: retain the fence and retry this same step.
    Uncertain,
}

/// Permission to acknowledge one authenticated STOP on one connection lifetime.
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub struct StopAcknowledgement {
    connection: ConnectionRef,
    stopped: Stopped,
}

impl StopAcknowledgement {
    /// The original or retrying STOP connection; never a replacement generation.
    pub const fn connection(self) -> ConnectionRef {
        self.connection
    }

    /// The STOPPED frame, available after durability and the revocation barrier.
    /// It makes no claim about delivery settlement or already-submitted bytes.
    pub const fn acknowledgement(self) -> Stopped {
        self.stopped
    }
}

impl<O: Observer> ShareLifecycle<O> {
    #[expect(
        clippy::needless_pass_by_value,
        reason = "consuming STOP authority prevents unauthenticated retirement"
    )]
    pub(super) fn stop(
        &mut self,
        connection: ConnectionRef,
        authority: StopAuthority,
    ) -> Action<'static> {
        let init = authority.init();
        if init.relay() != self.relay {
            return Action::Refused(Refusal::WrongRelay);
        }
        if init.route().share_id() != self.share {
            return Action::Refused(Refusal::WrongShare);
        }
        match self.state {
            State::Stopping(work) => {
                return Action::Refused(
                    match_stop(work.pending().fact, init)
                        .err()
                        .unwrap_or(Refusal::StopPending),
                );
            }
            State::Stopped(stopped) => {
                return match match_stop(stopped.fact, init) {
                    Ok(()) => acknowledge(connection, stopped),
                    Err(reason) => Action::Refused(reason),
                };
            }
            _ => {}
        }
        let cleanup = match self.stop_cleanup(init) {
            Ok(cleanup) => cleanup,
            Err(reason) => return Action::Refused(reason),
        };
        let Some(sequence) = self.next_sequence() else {
            return Action::Refused(Refusal::SequenceExhausted);
        };
        let pending = PendingStop::new(
            self.operation(connection, sequence),
            StopFact {
                route: init.route(),
                share_instance: init.share_instance(),
                stop_id: init.stop_id(),
            },
            cleanup,
        );
        let work = StopWork::Persist(pending);
        self.state = State::Stopping(work);
        Action::Stop(work)
    }

    pub(super) fn terminate(
        &mut self,
        credential: [u8; 16],
        stop_id: StopId,
        now: UnixMillis,
    ) -> Action<'static> {
        if !matches!(self.access_at(now).attribution(), Some(crate::access::Attribution::Credential { credential: id, .. }) if id == credential)
        {
            return Action::None;
        }
        let (registration, connection, cleanup) = match self.state {
            State::Reserved(pending) => (
                *pending.init.registration(),
                pending.id.connection(),
                StopCleanup::Reservation(pending.id),
            ),
            State::Published(published) => (
                published.route.registration,
                published.owner.connection(),
                StopCleanup::Owner(published.owner.connection()),
            ),
            State::Activating(commit) => (
                commit.route.route.registration,
                commit.route.owner,
                StopCleanup::Owner(commit.route.owner),
            ),
            State::Grace(grace) => (grace.route.registration, grace.owner, StopCleanup::None),
            State::Vacant | State::Stopping(_) | State::Stopped(_) => return Action::None,
        };
        let Some(sequence) = self.next_sequence() else {
            return Action::Refused(Refusal::SequenceExhausted);
        };
        let mut pending = PendingStop::new(
            self.operation(connection, sequence),
            StopFact {
                route: registration.route(),
                share_instance: registration.share_instance(),
                stop_id,
            },
            cleanup,
        );
        pending.origin = StopOrigin::Administrator;
        let work = StopWork::Persist(pending);
        self.state = State::Stopping(work);
        Action::Stop(work)
    }

    fn stop_cleanup(&self, init: &StopInit) -> Result<StopCleanup, Refusal> {
        let (registration, cleanup) = match self.state {
            State::Vacant => return Err(Refusal::NotFound),
            // A reservation is not authenticated ownership. An attacker naming
            // another instance must not prevent the sender's valid STOP.
            State::Reserved(pending) => return Ok(StopCleanup::Reservation(pending.id)),
            State::Published(published) => (
                published.route.registration,
                StopCleanup::Owner(published.owner.connection),
            ),
            State::Activating(commit) => (
                commit.route.route.registration,
                StopCleanup::Owner(commit.route.owner),
            ),
            State::Grace(route) => (route.route.registration, StopCleanup::None),
            State::Stopping(_) | State::Stopped(_) => unreachable!(),
        };
        match_registration(registration, init)?;
        Ok(cleanup)
    }

    pub(super) fn finish_stop(
        &mut self,
        work: StopWork,
        result: StopResult,
        now: UnixMillis,
    ) -> Action<'static> {
        if !matches!(self.state, State::Stopping(current) if current == work) {
            return Action::Refused(Refusal::StaleOperation);
        }
        if result == StopResult::Uncertain {
            return Action::Stop(work);
        }
        let next = match work {
            StopWork::Persist(pending) => StopWork::Retire(pending),
            StopWork::Retire(pending) => StopWork::Commit(StopCommit::new(pending, now)),
            StopWork::Commit(commit) => {
                let stopped = commit.stopped();
                self.state = State::Stopped(stopped);
                return match commit.pending.origin {
                    StopOrigin::Sender => acknowledge(commit.pending.id.connection, stopped),
                    StopOrigin::Administrator => Action::None,
                };
            }
        };
        self.state = State::Stopping(next);
        Action::Stop(next)
    }
}

fn match_registration(registration: Registration, init: &StopInit) -> Result<(), Refusal> {
    match_instance(registration.route(), registration.share_instance(), init)
}

fn match_instance(
    route: ShareRoute,
    instance: ShareInstance,
    init: &StopInit,
) -> Result<(), Refusal> {
    if route == init.route() && instance == init.share_instance() {
        Ok(())
    } else {
        Err(Refusal::StopMismatch)
    }
}

fn match_stop(stopped: StopFact, init: &StopInit) -> Result<(), Refusal> {
    match_instance(stopped.route, stopped.share_instance, init)?;
    if stopped.stop_id == init.stop_id() {
        Ok(())
    } else {
        Err(Refusal::Stopped)
    }
}

const fn acknowledge(connection: ConnectionRef, stopped: StoppedShare) -> Action<'static> {
    Action::Stopped(StopAcknowledgement {
        connection,
        stopped: Stopped::new(stopped.stop_id()),
    })
}
