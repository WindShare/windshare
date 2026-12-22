//! Short control lifetimes never reserve payload capacity or role admission.
use super::{ConnectionRef, Control, Error, Observer, RelayDecision, RelayStep, ShareRelay};
use crate::{
    clock::UnixMillis,
    error_frame::{ErrorFrame, RetryAfter},
    handshake::ConnectionRole,
    registration::{Registration, RegistrationMode},
};
use core::{num::NonZeroU64, time::Duration};

pub const CONTROL_LIFETIME: Duration = Duration::from_secs(30);
// Only when full, allow an idle slot to turn over within a sender's bounded STOP
// retries. A simultaneous burst still gets time for the first WebSocket round trip.
pub(super) const FIRST_FRAME_GRACE: Duration = Duration::from_millis(750);
// Short client retry floor for transient per-share capacity refusals, matching
// lifecycle and host admission pacing without assuming platform quota policies.
pub(super) const ADMISSION_RETRY: RetryAfter = match RetryAfter::from_millis(250) {
    Some(value) => value,
    None => unreachable!(),
};

/// Validated long-lived role promotion requested after lifecycle admission.
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum RoleRequest<'a> {
    Sender {
        mode: RegistrationMode,
        registration: &'a Registration,
    },
    Receiver,
}

impl RoleRequest<'_> {
    pub const fn role(&self) -> ConnectionRole {
        match self {
            Self::Sender { .. } => ConnectionRole::Sender,
            Self::Receiver => ConnectionRole::Receiver,
        }
    }
}

/// Host-level decision returned synchronously at the moment a validated
/// connection promotes out of the control pool.
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum RoleDecision {
    Allow,
    Refuse(RetryAfter),
}

/// Synchronous process-wide capacity gate consulted only after per-share
/// authorization and lifecycle validation succeed.
pub trait RoleGate {
    fn admit(&mut self, connection: ConnectionRef, request: RoleRequest<'_>) -> RoleDecision;
}

/// Default gate for hosts without a process-wide role pool (such as Cloudflare DO).
#[derive(Clone, Copy, Debug, Default)]
pub struct AllowAllRoles;

impl RoleGate for AllowAllRoles {
    fn admit(&mut self, _connection: ConnectionRef, _request: RoleRequest<'_>) -> RoleDecision {
        RoleDecision::Allow
    }
}

#[derive(Clone, Copy, Debug)]
pub struct HandshakeLimits {
    /// First-frame and STOP sockets share this bounded control reserve.
    pub concurrent: usize,
    /// Applies to new connections; promotion and closure never refund attempts.
    pub attempts: AttemptRate,
}

/// One token is replenished per interval; rejected or closed attempts are not refunded.
#[derive(Clone, Copy, Debug)]
pub struct AttemptRate {
    pub burst: u32,
    pub refill: Duration,
}

#[derive(Clone, Copy, Debug)]
pub struct AttemptLimiter {
    burst: u32,
    refill_millis: NonZeroU64,
    tokens: u32,
    updated: UnixMillis,
}

impl AttemptLimiter {
    /// # Errors
    /// Refuses zero or unrepresentable rate bounds.
    pub fn new(rate: AttemptRate, now: UnixMillis) -> Result<Self, Error> {
        let refill_millis = u64::try_from(rate.refill.as_millis())
            .ok()
            .and_then(NonZeroU64::new)
            .ok_or(Error::Configuration)?;
        if rate.burst == 0 {
            return Err(Error::Configuration);
        }
        Ok(Self {
            burst: rate.burst,
            refill_millis,
            tokens: rate.burst,
            updated: now,
        })
    }

    pub const fn burst(&self) -> u32 {
        self.burst
    }

    /// A backwards clock neither replenishes tokens nor moves the refill origin.
    pub fn attempt(&mut self, now: UnixMillis) -> bool {
        self.attempt_with_reserve(now, 0)
    }

    /// Keeps at least `reserve` tokens untouched, preserving burst headroom
    /// and subsequent refills for higher-priority callers.
    pub fn attempt_with_reserve(&mut self, now: UnixMillis, reserve: u32) -> bool {
        let interval = self.refill_millis.get();
        let elapsed = now.0.saturating_sub(self.updated.0);
        let refill = elapsed / interval;
        if refill != 0 {
            self.tokens = self
                .tokens
                .saturating_add(u32::try_from(refill).unwrap_or(u32::MAX))
                .min(self.burst);
            self.updated.0 = now.0 - elapsed % interval;
        }
        if self.tokens <= reserve {
            return false;
        }
        self.tokens -= 1;
        true
    }
}

impl<O: Observer> ShareRelay<O> {
    pub(super) fn refuse_admission(
        &mut self,
        connection: ConnectionRef,
        retry_after: RetryAfter,
        now: UnixMillis,
        step: &mut RelayStep,
    ) -> Error {
        Self::send(
            step,
            connection,
            Control::Error(ErrorFrame::Admission(retry_after)),
        );
        self.disconnect(connection, now, step);
        Error::Capacity
    }

    pub(super) fn admit_role(
        &mut self,
        connection: ConnectionRef,
        request: RoleRequest<'_>,
        now: UnixMillis,
        step: &mut RelayStep,
        gate: &mut impl RoleGate,
    ) -> Result<(), Error> {
        let role = request.role();
        let ledger = match self.generations.prepare_role(connection, role) {
            Ok(Some(ledger)) => ledger,
            Ok(None) => return Ok(()),
            Err(Error::Capacity) => {
                self.trace(
                    Some(connection),
                    RelayDecision::RoleCapacity {
                        role,
                        usage: self.connection_usage(),
                    },
                    now,
                );
                return Err(self.refuse_admission(connection, ADMISSION_RETRY, now, step));
            }
            Err(error) => {
                self.disconnect(connection, now, step);
                return Err(error);
            }
        };
        if let RoleDecision::Refuse(retry_after) = gate.admit(connection, request) {
            self.trace(
                Some(connection),
                RelayDecision::HostRoleCapacity { role, retry_after },
                now,
            );
            return Err(self.refuse_admission(connection, retry_after, now, step));
        }
        self.generations.commit_role(connection, role, ledger);
        self.trace(Some(connection), RelayDecision::RoleAdmitted(role), now);
        Ok(())
    }
}
