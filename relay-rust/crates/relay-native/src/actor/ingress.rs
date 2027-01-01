use super::{Actor, Environment, Event, Persistence};
use crate::connection::{Outbox, Refusal};
use anyhow::{Context, Result};
use std::collections::BTreeMap;
use windshare_relay_core::{
    error_frame::ErrorFrame,
    identifiers::ShareId,
    ingress::{self, Control, FrameKind},
    lifecycle::ConnectionRef,
    sessions::OpaqueHeader,
    share::{Error, Input, Output, RelayStep, RoleDecision, RoleGate, RoleRequest},
};

pub(super) struct HostRoleGate<'a> {
    pub(super) share: ShareId,
    pub(super) residency: Option<&'a crate::node::access::Residency>,
    pub(super) ports: &'a BTreeMap<ConnectionRef, Outbox>,
}

impl RoleGate for HostRoleGate<'_> {
    fn admit(&mut self, connection: ConnectionRef, request: RoleRequest<'_>) -> RoleDecision {
        let Some(outbox) = self.ports.get(&connection) else {
            // Event::Control checks port membership before entering the kernel;
            // fail closed so a missing port can never silently bypass host limits.
            tracing::error!(
                event = "connection_role_port_missing",
                share = ?self.share,
                ?connection,
                role = ?request.role(),
            );
            return RoleDecision::Refuse(crate::config::ADMISSION_RETRY);
        };
        // REGISTER has reserved this share, JOIN and RESUME target its live
        // route. A socket may predate both the route and its current owner.
        let Some(residency) = self.residency else {
            tracing::error!(
                event = "connection_role_residency_missing",
                share = ?self.share,
                ?connection,
                role = ?request.role(),
            );
            return RoleDecision::Refuse(crate::config::ADMISSION_RETRY);
        };
        match outbox
            .admission()
            .promote_role(request, residency.role_tier())
        {
            Ok(()) => RoleDecision::Allow,
            Err(Refusal::ShareMismatch) => {
                // Event::Connected binds admission.share to Actor.identity.share and
                // relay-core validates registration.share_id before RoleGate; reaching
                // this branch means a core invariant broke.
                tracing::error!(
                    event = "connection_role_invariant_failed",
                    share = ?self.share,
                    ?connection,
                    role = ?request.role(),
                    reason = %Refusal::ShareMismatch,
                );
                RoleDecision::Refuse(crate::config::ADMISSION_RETRY)
            }
            Err(_) => RoleDecision::Refuse(crate::config::ADMISSION_RETRY),
        }
    }
}

impl<S: Persistence, E: Environment> Actor<S, E> {
    pub(super) fn event(&mut self, event: Event) -> Result<()> {
        self.enforce_access_if_changed()?;
        let now = self.environment.now();
        let step = match event {
            Event::Unattached => return Ok(()),
            Event::Connected(connection, mut writer) => {
                let admission_share = writer.admission().share();
                if admission_share != self.identity.share {
                    // Reject misbound sockets at the actor boundary across every role
                    // (sender, receiver, STOP) without sending ErrorAdmission or inflating
                    // admission_refusals; dropping `writer` aborts only this socket.
                    tracing::error!(
                        event = "connection_share_mismatch",
                        share = ?self.identity.share,
                        admission_share = ?admission_share,
                        ?connection,
                        source = %writer.source(),
                    );
                    return Ok(());
                }
                writer.set_wake(std::sync::Arc::clone(&self.scheduling));
                self.ports.insert(connection, *writer);
                let step = self.relay.handle(Input::Connected(connection), now);
                let refusal_close = (step.refusal == Some(Error::Capacity)).then_some(connection);
                return self.outputs_with_close(step, refusal_close);
            }
            Event::Control(connection, frame) => {
                if !self.ports.contains_key(&connection) {
                    return Ok(());
                }
                let inspected = ingress::inspect(connection, &frame);
                if let Some(operation) = inspected.operation {
                    self.relay.observer_mut().request(connection, operation);
                }
                let input = match inspected.control {
                    Control::Authorize(request) => {
                        let begin = self.relay.handle(Input::Authorizing(&request), now);
                        if let Some(error) = begin.refusal {
                            tracing::debug!(event = "ingress_refused", share = ?self.identity.share, ?connection, ?error);
                            return self.outputs(begin);
                        }
                        self.outputs(begin)?;
                        let decision = self.authorize(&request, now);
                        Input::Register(request.resolve(decision, now))
                    }
                    Control::Ready(input) => {
                        let kind = inspected.kind;
                        if let Some(reason) = self.control_access_refusal(kind, now) {
                            return self.refuse_connection_access(connection, kind, reason, now);
                        }
                        if kind == FrameKind::Join
                            && self.refuse_join_on_owner_control_backpressure(connection, now)?
                        {
                            return Ok(());
                        }
                        input
                    }
                };
                let step = self.relay.handle_with(
                    input,
                    now,
                    &mut HostRoleGate {
                        share: self.identity.share,
                        residency: self.residency.as_ref(),
                        ports: &self.ports,
                    },
                );
                let refusal_close = (step.refusal == Some(Error::Capacity)).then_some(connection);
                if let Some(error) = step.refusal {
                    tracing::debug!(event = "ingress_refused", share = ?self.identity.share, ?connection, ?error);
                }
                return self.outputs_with_close(step, refusal_close);
            }
            Event::Frame(connection, bytes) => return self.receive(connection, bytes),
            Event::Unsupported(connection) => {
                self.relay.handle(Input::Unsupported(connection), now)
            }
            Event::Writable(connection) => {
                self.windows.writable(connection);
                self.outputs(RelayStep::default())?;
                return self.pump(connection);
            }
            Event::Disconnected(connection) => {
                self.ports.remove(&connection);
                self.relay.handle(Input::Disconnected(connection), now)
            }
            Event::Closed(connection, applied) => {
                self.ports.remove(&connection);
                // The joined supervisor proves transport release; dropping the
                // destination port also destroys its unsubmitted queue.
                tracing::debug!(event = "connection_released", share = ?self.identity.share, ?connection);
                let step = self.relay.handle(Input::Closed(connection), now);
                let _ = applied.send(self.relay.observer_mut().closed(connection));
                step
            }
        };
        self.outputs(step)
    }

    fn receive(&mut self, source: ConnectionRef, bytes: Vec<u8>) -> Result<()> {
        if !self.ports.contains_key(&source) {
            return Ok(());
        }
        let now = self.environment.now();
        let header = match OpaqueHeader::decode(&bytes) {
            Ok(header) => header,
            Err(error) => {
                tracing::debug!(event = "opaque_frame_invalid", share = ?self.identity.share, ?source, ?error);
                let step = self.relay.handle(Input::Disconnected(source), now);
                return self.outputs(step);
            }
        };
        let mut step = self.relay.handle(Input::Frame { source, header }, now);
        if let Some(error) = step.refusal {
            tracing::debug!(event = "ingress_refused", share = ?self.identity.share, connection = ?source, ?error);
        }
        let receipt = step
            .outputs
            .iter()
            .position(|output| matches!(output, Output::Received(_)))
            .map(|index| step.outputs.remove(index));
        let destination = if let Some(Output::Received(receipt)) = receipt {
            let destination = receipt.flow().destination();
            let attribution = self
                .attribution()
                .context("accepted relay payload has no resident attribution")?;
            let queued = self
                .ports
                .get_mut(&destination)
                .is_some_and(|port| port.queue(receipt, bytes, attribution).is_ok());
            if !queued {
                tracing::warn!(event = "payload_queue_unavailable", share = ?self.identity.share,
                    ?source, ?destination, session = ?header.session());
                // Dropping accepted bytes is not consumption. Retire the destination
                // and let exact discard/physical-release evidence settle its debt.
                step.outputs.extend(
                    self.relay
                        .handle(Input::Disconnected(destination), now)
                        .outputs,
                );
            }
            Some(destination)
        } else {
            None
        };
        // Execute expiration/discard effects before attempting the synchronous
        // handoff. The receipt never leaves its exact payload's destination queue.
        self.outputs(step)?;
        if let Some(destination) = destination {
            self.pump(destination)?;
        }
        Ok(())
    }

    fn refuse_join_on_owner_control_backpressure(
        &mut self,
        connection: ConnectionRef,
        now: windshare_relay_core::clock::UnixMillis,
    ) -> Result<bool> {
        let Some((owner, pending_settlements)) = self.relay.owner_control_obligation(connection)
        else {
            return Ok(false);
        };
        // Keep headroom for every active session's eventual settlement plus
        // this joiner's startup grant/settlement and owner lifecycle controls.
        let required = pending_settlements
            + crate::config::SESSION_CONTROL_FRAMES
            + crate::config::OWNER_LIFECYCLE_CONTROL_RESERVE;
        let available = self
            .ports
            .get(&owner)
            .map_or(0, crate::connection::Outbox::control_permits);
        if available >= required {
            return Ok(false);
        }
        tracing::warn!(
            event = "join_deferred_owner_control_backpressure",
            share = ?self.identity.share,
            ?connection,
            ?owner,
            pending_settlements,
            available,
            required
        );
        self.refuse_control(
            connection,
            ErrorFrame::Admission(crate::config::ADMISSION_RETRY),
            now,
        )?;
        Ok(true)
    }

    // Host policy may refuse before the kernel produces any control output.
    // Such replies share the kernel's outcome vocabulary and drain budgets.
    pub(super) fn refuse_control(
        &mut self,
        connection: ConnectionRef,
        error: ErrorFrame,
        now: windshare_relay_core::clock::UnixMillis,
    ) -> Result<()> {
        if let Some(port) = self.ports.remove(&connection) {
            let capacity = matches!(error, ErrorFrame::Admission(_));
            if capacity {
                self.node.metrics.admission_refused();
            }
            self.relay.observer_mut().refused(connection, error);
            if port.control(error.encode().to_vec()).is_ok() {
                if capacity {
                    port.finish_refusal();
                } else {
                    port.finish();
                }
            }
        }
        let step = self.relay.handle(Input::Disconnected(connection), now);
        self.outputs(step)
    }

    pub(super) fn pump(&mut self, connection: ConnectionRef) -> Result<()> {
        self.enforce_access_if_changed()?;
        let Some(attribution) = self.attribution() else {
            return Ok(());
        };
        while let Some(step) = self
            .ports
            .get_mut(&connection)
            .and_then(|port| port.submit_next(&mut self.relay, self.environment.now(), attribution))
        {
            self.outputs(step)?;
        }
        Ok(())
    }
}
