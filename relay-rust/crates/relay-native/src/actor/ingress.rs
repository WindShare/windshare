use super::{Actor, Environment, Event, Persistence};
use crate::connection::Outbox;
use anyhow::{Context, Result};
use std::collections::BTreeMap;
use windshare_relay_core::{
    ingress::{Control, FrameKind},
    lifecycle::ConnectionRef,
    sessions::OpaqueHeader,
    share::{Error, Input, Output, RelayStep, RoleDecision, RoleGate, RoleRequest},
};

struct HostRoleGate<'a> {
    ports: &'a BTreeMap<ConnectionRef, Outbox>,
}

impl RoleGate for HostRoleGate<'_> {
    fn admit(&mut self, connection: ConnectionRef, request: RoleRequest<'_>) -> RoleDecision {
        let Some(admission) = self.ports.get(&connection).and_then(Outbox::admission) else {
            return RoleDecision::Allow;
        };
        if admission.promote_role(request).is_ok() {
            RoleDecision::Allow
        } else {
            RoleDecision::Refuse(crate::config::ADMISSION_RETRY)
        }
    }
}

impl<S: Persistence, E: Environment> Actor<S, E> {
    pub(super) fn event(&mut self, event: Event) -> Result<()> {
        self.enforce_access_if_changed()?;
        let now = self.environment.now();
        let step = match event {
            Event::Connected(connection, mut writer) => {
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
                let input = match Control::inspect(connection, &frame) {
                    Control::Authorize(request) => {
                        let decision = self.authorize(&request);
                        Input::Register(request.resolve(decision, now))
                    }
                    Control::Ready(input) => {
                        let kind = FrameKind::classify(&frame);
                        if let Some(reason) = self.control_access_refusal(kind) {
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
                let mut step =
                    self.relay
                        .handle_with(input, now, &mut HostRoleGate { ports: &self.ports });
                let refusal_close = (step.refusal == Some(Error::Capacity)).then_some(connection);
                self.disconnect_refused(connection, &mut step);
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
                let _ = applied.send(());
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
        self.disconnect_refused(source, &mut step);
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

    fn disconnect_refused(&mut self, connection: ConnectionRef, step: &mut RelayStep) {
        if let Some(error) = step.refusal {
            tracing::debug!(event = "ingress_refused", share = ?self.identity.share, ?connection, ?error);
            step.outputs.extend(
                self.relay
                    .handle(Input::Disconnected(connection), self.environment.now())
                    .outputs,
            );
        }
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
        self.refuse_capacity(connection, now)?;
        Ok(true)
    }

    fn refuse_capacity(
        &mut self,
        connection: ConnectionRef,
        now: windshare_relay_core::clock::UnixMillis,
    ) -> Result<()> {
        let error = windshare_relay_core::error_frame::ErrorFrame::Admission(
            crate::config::ADMISSION_RETRY,
        );
        if let Some(port) = self.ports.remove(&connection) {
            self.node.metrics.admission_refused();
            if port.control(error.encode().to_vec()).is_ok() {
                port.finish_refusal();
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
