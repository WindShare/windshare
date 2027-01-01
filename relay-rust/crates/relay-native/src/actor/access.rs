use super::{Actor, Environment, Persistence};
use crate::node::access::{Authorization, Refusal, RefusalReason};
use anyhow::{Result, anyhow};
use windshare_relay_access::usage::MILLIS_PER_SECOND;
use windshare_relay_core::{
    access::{Attribution, RegistrationDecision, RegistrationRequest},
    clock::UnixMillis,
    error_frame::ErrorFrame,
    ingress::FrameKind,
    lifecycle::{ConnectionRef, RouteAccess},
    share::Input,
};

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub(super) enum RevocationReason {
    AccessPolicy,
    PublicDailyBudgetExhausted,
}

impl RevocationReason {
    const fn as_str(self) -> &'static str {
        match self {
            Self::AccessPolicy => "access_policy",
            Self::PublicDailyBudgetExhausted => "public_daily_budget_exhausted",
        }
    }

    const fn error_frame(self) -> ErrorFrame {
        match self {
            Self::AccessPolicy => ErrorFrame::AccessDenied,
            Self::PublicDailyBudgetExhausted => {
                ErrorFrame::AccessUnavailable(crate::node::SERVICE_RETRY_AFTER)
            }
        }
    }
}

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
struct ResidentRevocation {
    attribution: Attribution,
    reason: RevocationReason,
}

impl<S: Persistence, E: Environment> Actor<S, E> {
    pub(super) fn attribution(&self) -> Option<Attribution> {
        self.residency
            .as_ref()
            .map(crate::node::access::Residency::attribution)
    }

    pub(super) fn request_resident_refresh(&self) {
        // JOIN and RESUME need no bearer. The resident owns the bandwidth,
        // even if the connecting socket presented another credential.
        if let Some(attribution) = self.attribution() {
            self.node
                .usage
                .request_refresh_if_stale(attribution, |issuer, account| {
                    let now = self.environment.now().0 / MILLIS_PER_SECOND;
                    self.node.access.allowance(issuer, account, now)
                });
        }
    }

    pub(super) fn restore_residency(&mut self) -> Result<()> {
        if let Some(attribution) = self.relay.access_at(self.environment.now()).attribution() {
            self.residency = Some(
                self.node
                    .access
                    .restore(self.identity.share, attribution)
                    .map_err(|reason| anyhow!("restore resident share: {reason:?}"))?,
            );
        }
        Ok(())
    }

    // The confirmed descriptor can lag both expiry and the next reservation
    // while the ordered storage queue drains. Only the kernel owns admission.
    pub(super) fn sync_residency(&mut self, now: UnixMillis) -> RouteAccess {
        let access = self.relay.access_at(now);
        if matches!(access, RouteAccess::Resident(_)) {
            return access;
        }
        if let Some(residency) = self.residency.take() {
            let attribution = residency.attribution();
            let stopped = access == RouteAccess::Fenced;
            if stopped {
                // Already-admitted sockets (such as an uncredentialed STOP draining
                // WS2Y/Close) keep this share's owner-egress attribution after the
                // concurrency slot is freed.
                for port in self.ports.values() {
                    port.retain_share_attribution(attribution);
                }
                // STOP fences new traffic immediately, but a crash before its
                // first commit can still leave a recoverable publisher.
                self.generation.hold_residency(residency);
            }
            tracing::debug!(
                event = "share_route_detached",
                share = ?self.identity.share,
                ?attribution,
                stopped,
            );
        }
        access
    }

    pub(super) fn authorize(
        &mut self,
        request: &RegistrationRequest,
        now: UnixMillis,
    ) -> RegistrationDecision {
        let fenced = self.sync_residency(now) == RouteAccess::Fenced;
        let connection = request.connection();
        let Some(port) = self.ports.get(&connection) else {
            tracing::info!(
                event = "registration_authorized",
                share = ?self.identity.share,
                attempt = ?connection,
                decision = ?RegistrationDecision::Denied,
                reason = RefusalReason::ConnectionMissing.as_str(),
            );
            return RegistrationDecision::Denied;
        };
        let now_seconds = now.0 / MILLIS_PER_SECOND;
        let outcome =
            match self
                .node
                .access
                .authorize(self.identity.share, port.bearer(), now_seconds)
            {
                Authorization::Granted {
                    attribution,
                    class,
                    allowance,
                } => {
                    if self.node.public_budget_refuses_attribution(attribution) {
                        Authorization::Refused(Refusal {
                            decision: RegistrationDecision::Unavailable(
                                crate::node::SERVICE_RETRY_AFTER,
                            ),
                            reason: RefusalReason::PublicDailyBudgetExhausted,
                        })
                    } else if let Some(residency) = &self.residency {
                        if residency.attribution() == attribution {
                            Authorization::Granted {
                                attribution,
                                class,
                                allowance,
                            }
                        } else {
                            Authorization::Refused(Refusal::denied(
                                RefusalReason::AttributionMismatch,
                            ))
                        }
                    } else if fenced {
                        // Refusal is certain for this input at this exact instant.
                        // A retained receipt must not consume live quota.
                        Authorization::Granted {
                            attribution,
                            class,
                            allowance,
                        }
                    } else {
                        match self.node.access.reserve(
                            self.identity.share,
                            attribution,
                            port.source(),
                        ) {
                            Ok(residency) => {
                                self.residency = Some(residency);
                                Authorization::Granted {
                                    attribution,
                                    class,
                                    allowance,
                                }
                            }
                            Err(refusal) => Authorization::Refused(refusal),
                        }
                    }
                }
                refused @ Authorization::Refused(_) => refused,
            };
        match outcome {
            Authorization::Granted {
                attribution,
                class,
                allowance,
            } => {
                let decision = RegistrationDecision::Granted(attribution);
                tracing::info!(
                    event = "registration_authorized",
                    share = ?self.identity.share,
                    attempt = ?connection,
                    source = %port.source(),
                    ?decision,
                    policy_class = ?class,
                    authority_allowance = ?allowance,
                );
                decision
            }
            Authorization::Refused(refusal) => {
                tracing::info!(
                    event = "registration_authorized",
                    share = ?self.identity.share,
                    attempt = ?connection,
                    source = %port.source(),
                    decision = ?refusal.decision,
                    reason = refusal.reason.as_str(),
                );
                refusal.decision
            }
        }
    }

    fn resident_revocation(&self) -> Option<ResidentRevocation> {
        // Fresh registration resolves the bearer before live policy can revoke a share.
        let attribution = self.attribution()?;
        if !self.node.access.allowed(self.identity.share, attribution) {
            Some(ResidentRevocation {
                attribution,
                reason: RevocationReason::AccessPolicy,
            })
        } else if self.node.public_budget_refuses_attribution(attribution) {
            Some(ResidentRevocation {
                attribution,
                reason: RevocationReason::PublicDailyBudgetExhausted,
            })
        } else {
            None
        }
    }

    // Steady-state transfer controls (`DeliveryConsumed`, `ConnectionProbe`,
    // `SettlementAck`, `SessionAdmitted`) rely on the lock-free `access_changes`
    // edge check. Handshake controls that establish or restore access to a
    // resident share must re-check live policy because a prior revocation may
    // already have been consumed while the share sat in Grace or after restart.
    const fn requires_resident_access(kind: FrameKind) -> bool {
        matches!(
            kind,
            FrameKind::RegisterInit
                | FrameKind::ResumeCredential
                | FrameKind::RegisterProof
                | FrameKind::DescriptorUpload
                | FrameKind::Join
        )
    }

    pub(super) fn control_access_refusal(
        &mut self,
        kind: FrameKind,
        now: UnixMillis,
    ) -> Option<RevocationReason> {
        if !Self::requires_resident_access(kind) {
            return None;
        }
        self.sync_residency(now);
        if let Some(revocation) = self.resident_revocation() {
            return Some(revocation.reason);
        }
        // A direct share block outlives residency.
        if kind == FrameKind::Join
            && self.residency.is_none()
            && self.node.access.share_blocked(self.identity.share)
        {
            return Some(RevocationReason::AccessPolicy);
        }
        None
    }

    // Every policy or public-budget revocation bumps `access_changes`, so the
    // steady-state frame path only performs a lock-free version check.
    pub(super) fn enforce_access_if_changed(&mut self) -> Result<()> {
        if self.access_changes.has_changed().unwrap_or(true) {
            let _ = self.access_changes.borrow_and_update();
            return self.enforce_access();
        }
        Ok(())
    }

    pub(super) fn enforce_access(&mut self) -> Result<()> {
        self.sync_residency(self.environment.now());
        let Some(revocation) = self.resident_revocation() else {
            return Ok(());
        };
        let connections: Vec<_> = self.ports.keys().copied().collect();
        if !connections.is_empty() {
            tracing::warn!(
                event = "share_access_revoked",
                share = ?self.identity.share,
                attribution = ?revocation.attribution,
                reason = revocation.reason.as_str()
            );
        }
        for connection in connections {
            self.ports.remove(&connection);
            let step = self
                .relay
                .handle(Input::Disconnected(connection), self.environment.now());
            self.outputs(step)?;
        }
        Ok(())
    }

    // Only refuses this handshake socket. Active sessions are torn down by the
    // edge-triggered `enforce_access_if_changed` sweep so concurrent pending
    // handshakes (or an in-progress STOP) each receive their own protocol reply.
    pub(super) fn refuse_connection_access(
        &mut self,
        connection: ConnectionRef,
        kind: FrameKind,
        reason: RevocationReason,
        now: UnixMillis,
    ) -> Result<()> {
        let error = reason.error_frame();
        self.relay.observer_mut().refused(connection, error);
        tracing::warn!(
            event = "share_control_access_refused",
            share = ?self.identity.share,
            ?connection,
            ?kind,
            attribution = self.attribution().map(tracing::field::debug),
            reason = reason.as_str(),
            ?error
        );
        if let Some(port) = self.ports.remove(&connection)
            && port.control(error.encode().to_vec()).is_ok()
        {
            port.finish();
        }
        let step = self.relay.handle(Input::Disconnected(connection), now);
        self.outputs(step)
    }
}
