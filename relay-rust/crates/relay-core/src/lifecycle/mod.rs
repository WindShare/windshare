//! Single-share route authority, independent of storage and sockets.
//!
//! [`crate::share::ShareRelay`] composes this state machine with sessions, delivery,
//! deadlines and ordered storage completions. Direct users must preserve the
//! ordering expressed by [`Effects`]; every event checks absolute deadlines.
//! Publication and RESUME first enter activation: only confirmation of the
//! exact ownership write makes the route serve and permits REGISTERED. The
//! original handshake deadline also bounds this final confirmation.
//!
//! REGISTER atomically stores ownership with its descriptor. Uncertain writes
//! retain the exact obligation; expiry or owner loss queues grace behind it.
//! A late confirmation cannot reactivate an expired, disconnected or stopped owner.
//! Owner loss starts a fixed grace; RESUME replaces only the ownership observed
//! before its challenge, never an owner it did not authenticate against.
//!
//! [`ShareLifecycle::restore`] takes the authoritative [`Record`], preventing an
//! empty actor from replacing committed ownership, grace or STOP.
//! Surviving sockets retain their ownership and validated session identities.
//!
//! STOP revokes authority immediately, persists its cleanup obligation after
//! earlier writes, retires exact participants, then commits before acknowledging.
//! The aggregate retains those obligations and applies revocation to sessions.

mod activation;
mod effect;
mod observation;
mod operation;
mod record;
mod restoration;
mod session;
mod stopping;

pub use activation::OwnershipCommit;
pub use effect::{Action, Cancellation, Effects, Event, Expiration, Refusal};
pub use observation::{Decision, Observation, ObservedEvent, Observer, Phase};
pub use operation::{
    ConnectionRef, Incarnation, OperationId, OwnershipEpoch, OwnershipId, Publication,
    PublishedRegistration, RegistrationCommit, Reservation, ResumeAttempt, Resumption,
};
pub use record::{
    EncodedRecord, GraceRoute, MAX_RECORD_BYTES, OwnedRoute, PublishedRoute, Record, RecordError,
    RestoreError, StoppedShare,
};
#[cfg(feature = "hibernation")]
pub use restoration::{Restoration, SessionRestore};
pub use session::Joined;
pub use stopping::{
    PendingStop, StopAcknowledgement, StopCleanup, StopCommit, StopResult, StopStep, StopWork,
};

use core::{num::NonZeroU64, time::Duration};

use crate::{
    clock::UnixMillis,
    identifiers::{RelayIdentity, ShareId},
    registration::{RegisterInit, Registration, RegistrationMode},
};
use observation::{decision, event_context};
use operation::Pending;

/// Time reserved for a disconnected sender to detect loss and resume its share.
pub const SENDER_GRACE: Duration = Duration::from_secs(60);

/// How long the relay answers with a receipt after the revocation barrier.
pub const STOP_RETENTION: Duration = Duration::from_hours(24);

#[derive(Debug)]
enum State {
    Vacant,
    Reserved(Pending),
    Activating(OwnershipCommit),
    Published(PublishedRegistration),
    // Keeps the lost ownership, so a resume admitted while that owner was
    // live still commits after it disconnects.
    Grace(GraceRoute),
    Stopping(StopWork),
    Stopped(StoppedShare),
}

/// The live or lost ownership a resume would replace.
#[derive(Clone, Copy)]
struct Incumbent {
    ownership: OwnershipId,
    route: PublishedRoute,
    live: bool,
}

/// One share's route authority. No clock, random source, storage or socket is
/// owned here; platform hosts provide inputs and execute decisions.
#[derive(Debug)]
pub struct ShareLifecycle<O> {
    relay: RelayIdentity,
    share: ShareId,
    incarnation: Incarnation,
    last_sequence: u64,
    state: State,
    observer: O,
}

impl<O: Observer> ShareLifecycle<O> {
    pub(crate) const fn observer_mut(&mut self) -> &mut O {
        &mut self.observer
    }

    /// Constructs the share actor for `relay` and `share` from its durable `record`
    /// after a cold start or process restart (with no surviving sockets).
    ///
    /// # Errors
    ///
    /// Returns a [`RestoreError`] when the record names another relay or share,
    /// or was minted by `incarnation`.
    pub fn restore(
        relay: RelayIdentity,
        share: ShareId,
        record: Option<Record>,
        incarnation: Incarnation,
        observer: O,
        now: UnixMillis,
    ) -> Result<(Self, Action<'static>), RestoreError> {
        Self::restore_inner(relay, share, record, &[], incarnation, observer, now)
    }

    /// Constructs the share actor over surviving hibernated sockets and their
    /// recorded session snapshots.
    ///
    /// # Errors
    ///
    /// Returns a [`RestoreError`] when the record names another relay or share,
    /// or was minted by `incarnation`.
    #[cfg(feature = "hibernation")]
    pub fn restore_hibernated(
        relay: RelayIdentity,
        share: ShareId,
        restoration: Restoration<'_>,
        incarnation: Incarnation,
        observer: O,
        now: UnixMillis,
        install: impl FnMut(usize, SessionRestore),
    ) -> Result<(Self, Action<'static>), RestoreError> {
        let (mut lifecycle, action) = Self::restore_inner(
            relay,
            share,
            restoration.record,
            restoration.connections,
            incarnation,
            observer,
            now,
        )?;
        lifecycle.restore_sessions(&restoration, now, install);
        Ok((lifecycle, action))
    }

    fn restore_inner(
        relay: RelayIdentity,
        share: ShareId,
        record: Option<Record>,
        connections: &[ConnectionRef],
        incarnation: Incarnation,
        observer: O,
        now: UnixMillis,
    ) -> Result<(Self, Action<'static>), RestoreError> {
        match record {
            Some(record) if record.relay() != relay => return Err(RestoreError::ForeignRelay),
            Some(record) if record.share() != share => return Err(RestoreError::ForeignShare),
            Some(Record::Stopping(pending))
                if pending.id().incarnation() == incarnation
                    || pending
                        .cleanup()
                        .operation()
                        .is_some_and(|id| id.incarnation() == incarnation) =>
            {
                return Err(RestoreError::ReusedIncarnation);
            }
            _ => {}
        }
        let mut lifecycle = Self {
            relay,
            share,
            incarnation,
            last_sequence: 0,
            state: State::Vacant,
            observer,
        };
        let (action, operation, connection) = lifecycle.install(record, connections, now);
        let phase = lifecycle.phase();
        lifecycle.observe(
            now,
            ObservedEvent::Restore,
            operation,
            connection,
            phase,
            decision(&action),
        );
        Ok((lifecycle, action))
    }

    /// Returns lifecycle visibility without exposing mutable state.
    pub const fn phase(&self) -> Phase {
        match self.state {
            State::Vacant => Phase::Vacant,
            State::Reserved(_) => Phase::Reserved,
            State::Activating(_) => Phase::Activating,
            State::Published(_) => Phase::Published,
            State::Grace(_) => Phase::Grace,
            State::Stopping(_) => Phase::Stopping,
            State::Stopped(_) => Phase::Stopped,
        }
    }

    /// A reservation can already be stopped by an administrator, even though it
    /// has no durable record yet. A detached owner keeps the same authority.
    pub const fn registration_attribution(&self) -> Option<crate::access::Attribution> {
        match &self.state {
            State::Reserved(pending) => Some(pending.attribution),
            State::Activating(commit) => Some(commit.route.route.attribution()),
            State::Published(published) => Some(published.route.attribution()),
            State::Grace(grace) => Some(grace.route.attribution()),
            State::Vacant | State::Stopping(_) | State::Stopped(_) => None,
        }
    }

    /// Fresh admission can race a sleeping host's grace or reservation timer.
    pub(crate) fn resident_at(&self, now: UnixMillis) -> Option<crate::access::Attribution> {
        match self.state {
            State::Reserved(pending) if now >= pending.deadline => None,
            State::Grace(grace) if now >= grace.deadline => None,
            _ => self.registration_attribution(),
        }
    }

    pub(crate) fn stop_expired(&self, now: UnixMillis) -> bool {
        matches!(self.state, State::Stopped(stopped) if now >= stopped.expires_at())
    }

    /// Returns the next active deadline. Receipts expire lazily without a wakeup.
    /// An outstanding write still precedes ordered grace and STOP work.
    pub const fn deadline(&self) -> Option<UnixMillis> {
        match self.state {
            State::Reserved(pending) => Some(pending.deadline),
            State::Activating(commit) => Some(commit.deadline),
            State::Grace(route) => Some(route.deadline),
            State::Vacant | State::Published(_) | State::Stopping(_) | State::Stopped(_) => None,
        }
    }

    /// Applies one event. Authentication happens in `ControlHandshake`; host
    /// ownership completions cannot substitute for an authenticated upload.
    pub fn handle<'f>(&mut self, event: Event<'f>, now: UnixMillis) -> Effects<'f> {
        let owner_before = self.session_owner();
        // An authenticated publication can already have reached storage. STOP
        // owns that exact writer even if confirmation missed its deadline.
        let stop_activation = matches!(self.state, State::Activating(_))
            && matches!(event, Event::Stop { .. } | Event::Terminate { .. });
        let mut expiration = if stop_activation {
            None
        } else {
            self.expire(now)
        };
        let before = self.phase();
        let (observed, operation, connection) = event_context(&event);
        let action = match event {
            Event::Reserve {
                connection,
                init,
                deadline,
                attribution,
            } => self.reserve(connection, init, attribution, deadline, now),
            Event::Publish(publication) => self.publish(publication),
            Event::OwnershipCommitted(id) => self.ownership_committed(id),
            Event::Cancel { id, .. } => self.cancel(id, now),
            Event::BeginResume {
                connection,
                init,
                deadline,
            } => self.begin_resume(connection, init, deadline, now),
            Event::Resume(resumption) => self.resume(resumption, now),
            Event::OwnerDisconnected(owner) => self.detach(owner, now),
            Event::Stop {
                connection,
                authority,
            } => self.stop(connection, authority),
            Event::Terminate {
                credential,
                stop_id,
            } => self.terminate(credential, stop_id),
            Event::StopFinished { work, result } => self.finish_stop(work, result, now),
            Event::CheckJoin(share) => self.join(share),
            Event::Join { request, session } => self.join_session(request, session, now),
            Event::Tick => Action::None,
        };
        let operation = match &action {
            Action::Reserved(reservation) => Some(reservation.id()),
            Action::ResumeAdmitted(attempt) => Some(attempt.id()),
            Action::CommitOwnership(commit) => Some(commit.id()),
            Action::Joined(joined) => Some(joined.session.key().admission()),
            Action::Stop(work) => Some(work.pending().id()),
            _ => operation,
        };
        self.observe(
            now,
            observed,
            operation,
            connection,
            before,
            decision(&action),
        );
        // A refused termination leaves activation subject to its normal
        // deadline. A late final write may already be past retention.
        if stop_activation || self.stop_expired(now) {
            expiration = self.expire(now);
        }
        let revocation = self.session_revocation(owner_before);
        Effects {
            revocation,
            expiration,
            action,
        }
    }

    fn reserve(
        &mut self,
        connection: ConnectionRef,
        init: RegisterInit,
        attribution: crate::access::Attribution,
        deadline: UnixMillis,
        now: UnixMillis,
    ) -> Action<'static> {
        if init.registration().route().share_id() != self.share {
            return Action::Refused(Refusal::WrongShare);
        }
        if init.mode() != RegistrationMode::Fresh {
            return Action::Refused(Refusal::UnsupportedMode);
        }
        if now >= deadline {
            return Action::Refused(Refusal::Expired);
        }
        match self.state {
            State::Vacant => {}
            State::Stopping(_) => return Action::Refused(Refusal::StopPending),
            State::Stopped(stopped)
                if stopped.share_instance() == init.registration().share_instance() =>
            {
                return Action::Refused(Refusal::Stopped);
            }
            // Another instance must not overwrite a retained receipt.
            _ => return Action::Refused(Refusal::Occupied),
        }
        let Some(sequence) = self.next_sequence() else {
            return Action::Refused(Refusal::SequenceExhausted);
        };
        let pending = Pending {
            id: self.operation(connection, sequence),
            init,
            attribution,
            deadline,
        };
        self.state = State::Reserved(pending);
        Action::Reserved(Reservation(pending))
    }

    #[expect(
        clippy::needless_pass_by_value,
        reason = "publication consumes the authenticated upload capability"
    )]
    fn publish<'f>(&mut self, publication: Publication<'f>) -> Action<'f> {
        let State::Reserved(pending) = self.state else {
            return Action::Refused(Refusal::StaleOperation);
        };
        if pending.id != publication.id
            || pending.init != *publication.descriptor.registration().init()
            || pending.deadline != publication.deadline
        {
            return Action::Refused(Refusal::StaleOperation);
        }
        let route = PublishedRoute {
            relay: self.relay,
            registration: *pending.init.registration(),
            attribution: pending.attribution,
        };
        let registration = PublishedRegistration {
            owner: route.ownership(OwnershipEpoch::FIRST, pending.id.connection),
            route,
        };
        let ownership = self.activate(pending.id, &registration, pending.deadline, None);
        Action::Register(RegistrationCommit {
            ownership,
            descriptor: publication.descriptor.object(),
        })
    }

    fn cancel(&mut self, id: OperationId, now: UnixMillis) -> Action<'static> {
        match self.state {
            State::Reserved(pending) if pending.id == id => {
                self.state = State::Vacant;
                Action::Released(id)
            }
            State::Activating(commit) if commit.id == id => self.detach(id.connection(), now),
            _ => Action::Refused(Refusal::StaleOperation),
        }
    }

    fn begin_resume(
        &mut self,
        connection: ConnectionRef,
        init: RegisterInit,
        deadline: UnixMillis,
        now: UnixMillis,
    ) -> Action<'static> {
        if init.registration().route().share_id() != self.share {
            return Action::Refused(Refusal::WrongShare);
        }
        if init.mode() != RegistrationMode::Resume {
            return Action::Refused(Refusal::UnsupportedMode);
        }
        if now >= deadline {
            return Action::Refused(Refusal::Expired);
        }
        // An absent route still spends a challenge: only an authenticated
        // sender may learn the `NotFound` that permits publishing again.
        let ownership = match self.incumbent(init.registration()) {
            Ok(incumbent) => incumbent.map(|incumbent| incumbent.ownership),
            Err(refusal) => return Action::Refused(refusal),
        };
        if matches!(self.state, State::Activating(_)) {
            return Action::Refused(Refusal::Starting);
        }
        let Some(sequence) = self.next_sequence() else {
            return Action::Refused(Refusal::SequenceExhausted);
        };
        Action::ResumeAdmitted(ResumeAttempt {
            id: self.operation(connection, sequence),
            init,
            deadline,
            ownership,
        })
    }

    fn resume(&mut self, resumption: Resumption, now: UnixMillis) -> Action<'static> {
        let attempt = resumption.attempt;
        if attempt.id.relay != self.relay || attempt.id.share != self.share {
            return Action::Refused(Refusal::StaleOperation);
        }
        if now >= attempt.deadline {
            return Action::Refused(Refusal::Expired);
        }
        let current = match self.incumbent(attempt.init.registration()) {
            Ok(Some(current)) => current,
            Ok(None) => return Action::Refused(Refusal::NotFound),
            Err(refusal) => return Action::Refused(refusal),
        };
        // The durable ownership, not this actor's incarnation, fences the
        // commit: a restore over the observed owner left nothing to protect.
        if attempt.ownership != Some(current.ownership) {
            return Action::Refused(Refusal::ResumeStale);
        }
        let Some(epoch) = current.ownership.epoch.next() else {
            return Action::Refused(Refusal::SequenceExhausted);
        };
        let registration = PublishedRegistration {
            owner: current.route.ownership(epoch, attempt.id.connection),
            route: current.route,
        };
        Action::CommitOwnership(self.activate(
            attempt.id,
            &registration,
            attempt.deadline,
            current.live.then_some(current.ownership.connection),
        ))
    }

    /// Returns the ownership a resume of `registration` would replace now,
    /// `None` when no route exists, or why the share cannot be resumed.
    fn incumbent(&self, registration: &Registration) -> Result<Option<Incumbent>, Refusal> {
        let (held, incumbent) = match self.state {
            State::Vacant => return Ok(None),
            State::Reserved(pending) => (*pending.init.registration(), Err(Refusal::Starting)),
            State::Activating(commit) => (
                commit.route.route.registration,
                Ok(Incumbent {
                    ownership: commit.route.ownership(),
                    route: commit.route.route,
                    live: true,
                }),
            ),
            State::Published(published) => (
                published.route.registration,
                Ok(Incumbent {
                    ownership: published.owner,
                    route: published.route,
                    live: true,
                }),
            ),
            State::Grace(route) => (
                route.route.registration,
                Ok(Incumbent {
                    ownership: route.lost(),
                    route: route.route,
                    live: false,
                }),
            ),
            State::Stopping(_) => return Err(Refusal::StopPending),
            State::Stopped(stopped) => {
                let retired = stopped.route() == registration.route()
                    && stopped.share_instance() == registration.share_instance();
                return Err(if retired {
                    Refusal::Stopped
                } else {
                    Refusal::ResumeMismatch
                });
            }
        };
        if held != *registration {
            return Err(Refusal::ResumeMismatch);
        }
        incumbent.map(Some)
    }

    fn detach(&mut self, owner: ConnectionRef, now: UnixMillis) -> Action<'static> {
        let published = match self.state {
            State::Published(published) => published,
            State::Activating(commit) => commit.registration(),
            _ => return Action::Refused(Refusal::StaleOperation),
        };
        if published.owner.connection != owner {
            return Action::Refused(Refusal::StaleOperation);
        }
        let route = GraceRoute::new(
            published.route,
            published.owner,
            now.saturating_add(SENDER_GRACE),
        );
        self.state = State::Grace(route);
        Action::Detached(route)
    }

    fn join(&self, share: ShareId) -> Action<'static> {
        if share != self.share {
            return Action::Refused(Refusal::WrongShare);
        }
        match self.state {
            State::Vacant => Action::Refused(Refusal::NotFound),
            State::Reserved(_) | State::Activating(_) => Action::Refused(Refusal::Starting),
            State::Published(published) => Action::JoinReady(published),
            State::Grace(_) => Action::Refused(Refusal::SenderDetached),
            // STOP is irreversible once accepted; receivers should see Stopped
            // immediately rather than retry against an internal cleanup barrier.
            State::Stopping(_) | State::Stopped(_) => Action::Refused(Refusal::Stopped),
        }
    }

    fn expire(&mut self, now: UnixMillis) -> Option<Expiration> {
        let before = self.phase();
        let (operation, effect, decision) = match self.state {
            State::Reserved(pending) if now >= pending.deadline => {
                self.state = State::Vacant;
                (
                    Some(pending.id),
                    Expiration::Released(pending.id),
                    Decision::Released,
                )
            }
            State::Activating(commit) if now >= commit.deadline => {
                let registration = commit.registration();
                let grace = GraceRoute::new(
                    registration.route,
                    registration.owner,
                    now.saturating_add(SENDER_GRACE),
                );
                self.state = State::Grace(grace);
                (
                    Some(commit.id),
                    Expiration::Detached(grace),
                    Decision::Detached,
                )
            }
            State::Grace(route) if now >= route.deadline => {
                self.state = State::Vacant;
                (None, Expiration::Lapsed(route.route), Decision::Lapsed)
            }
            State::Stopped(stopped) if now >= stopped.expires_at() => {
                self.state = State::Vacant;
                (
                    None,
                    Expiration::Stopped(stopped),
                    Decision::StopExpired(stopped.stop_id()),
                )
            }
            _ => return None,
        };
        self.observe(
            now,
            ObservedEvent::Deadline,
            operation,
            operation.map(OperationId::connection),
            before,
            decision,
        );
        Some(effect)
    }

    /// Issues the next attempt or admission sequence; it never wraps.
    fn next_sequence(&mut self) -> Option<NonZeroU64> {
        let sequence = self
            .last_sequence
            .checked_add(1)
            .and_then(NonZeroU64::new)?;
        self.last_sequence = sequence.get();
        Some(sequence)
    }

    const fn operation(&self, connection: ConnectionRef, sequence: NonZeroU64) -> OperationId {
        OperationId {
            relay: self.relay,
            share: self.share,
            incarnation: self.incarnation,
            connection,
            sequence,
        }
    }
}

#[cfg(test)]
#[path = "lifecycle_tests.rs"]
mod tests;
