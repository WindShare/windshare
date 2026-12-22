use super::{Actor, Environment, Persistence};
use crate::config::STORAGE_RETRY;
use anyhow::{Result, anyhow, bail, ensure};
use std::collections::VecDeque;
use tokio::time::Instant;
use windshare_relay_core::{
    error_frame::ErrorFrame,
    flow::Counts,
    lifecycle::ConnectionRef,
    sessions::encode_descriptor,
    share::{Control, Input, Output, RelayStep, Work},
};

enum ScheduledOutput {
    Protocol(Output),
    ReplenishmentGrant {
        connection: ConnectionRef,
        grant: windshare_relay_core::flow::Grant,
    },
}

#[derive(Clone, Copy, Debug)]
enum ControlBudget {
    Protocol,
    ReplenishmentGrant,
}

impl<S: Persistence, E: Environment> Actor<S, E> {
    pub(super) fn outputs(&mut self, step: RelayStep) -> Result<()> {
        self.outputs_with_close(step, None)
    }

    pub(super) fn control_outputs(&mut self, step: RelayStep) -> Result<()> {
        // A successful admission may have displaced an idle socket. Only the
        // recipient of the retry notice should use the short refusal drain.
        let refusal_close = step.outputs.iter().find_map(|output| match output {
            Output::Send {
                connection,
                control: Control::Error(ErrorFrame::Admission(_)),
            } => Some(*connection),
            _ => None,
        });
        self.outputs_with_close(step, refusal_close)
    }

    fn outputs_with_close(
        &mut self,
        step: RelayStep,
        refusal_close: Option<ConnectionRef>,
    ) -> Result<()> {
        let mut outputs: VecDeque<_> = step
            .outputs
            .into_iter()
            .map(ScheduledOutput::Protocol)
            .collect();
        loop {
            while let Some(scheduled) = outputs.pop_front() {
                let follow = match scheduled {
                    ScheduledOutput::Protocol(output) => self.output(output, refusal_close)?,
                    ScheduledOutput::ReplenishmentGrant { connection, grant } => self.send(
                        connection,
                        Control::Grant(grant),
                        ControlBudget::ReplenishmentGrant,
                    )?,
                };
                if let Some(follow) = follow {
                    // Evidence completes this command before the next one runs:
                    // discard must enqueue its ordered settlement before Close.
                    for output in follow.outputs.into_iter().rev() {
                        outputs.push_front(ScheduledOutput::Protocol(output));
                    }
                }
            }
            let Some((flow, credit)) = self.windows.next(&self.relay, |source| {
                self.ports
                    .get(&source)
                    .is_some_and(crate::connection::Outbox::grant_available)
            }) else {
                return Ok(());
            };
            let now = self.environment.now();
            let step = self.relay.handle(Input::Grant { flow, credit }, now);
            outputs.extend(step.outputs.into_iter().map(|output| match output {
                Output::Send {
                    connection,
                    control: Control::Grant(grant),
                } if grant.flow == flow => {
                    ScheduledOutput::ReplenishmentGrant { connection, grant }
                }
                other => ScheduledOutput::Protocol(other),
            }));
            if let Some(error) = step.refusal {
                // An offer is advisory. Expiry or counter exhaustion retires only
                // this admission; its shared sender and siblings must stay live.
                self.windows.remove(flow);
                tracing::debug!(event = "delivery_window_refused", share = ?self.identity.share, ?flow, ?error);
                outputs.extend(
                    self.relay
                        .handle(
                            Input::Cancel {
                                participant: flow.permit().source(),
                                session: flow.session().wire_id(),
                            },
                            now,
                        )
                        .outputs
                        .into_iter()
                        .map(ScheduledOutput::Protocol),
                );
            }
        }
    }

    fn output(
        &mut self,
        output: Output,
        refusal_close: Option<ConnectionRef>,
    ) -> Result<Option<RelayStep>> {
        Ok(match output {
            Output::ChallengeNeeded(request) => Some(self.relay.handle(
                Input::Challenge {
                    request,
                    seed: self.environment.challenge()?,
                },
                self.environment.now(),
            )),
            Output::Send {
                connection,
                control,
            } => {
                if matches!(control, Control::Registered(_))
                    && let Some(residency) = &self.residency
                    && let Some(port) = self.ports.get(&connection)
                {
                    residency.sender_registered(port.source());
                }
                self.send(connection, control, ControlBudget::Protocol)?
            }
            Output::Close(connection) => {
                // Only an explicit kernel close drains ordered replies. Failure,
                // overflow and actor teardown abort instead of retaining writers.
                if let Some(port) = self.ports.remove(&connection) {
                    if refusal_close == Some(connection) {
                        port.finish_refusal();
                    } else {
                        port.finish();
                    }
                }
                None
            }
            Output::Work(work) => {
                self.persist(work)?;
                None
            }
            Output::Retry(id) => {
                self.retry = Some((Instant::now() + STORAGE_RETRY, id));
                None
            }
            Output::Discard(flow) => {
                self.windows.remove(flow);
                if let Some(port) = self.ports.get_mut(&flow.destination()) {
                    port.discard(flow);
                }
                // A missing port has already dropped its entire pending queue.
                tracing::debug!(event = "flow_queue_discarded", share = ?self.identity.share, ?flow);
                Some(
                    self.relay
                        .handle(Input::Discarded(flow), self.environment.now()),
                )
            }
            Output::DeliveryReady(connection) => {
                tracing::trace!(event = "delivery_schedule_ready", share = ?self.identity.share, ?connection);
                self.windows.wake(connection);
                None
            }
            Output::Received(_) => bail!("received receipt without its ingress payload"),
            Output::Reload => bail!("kernel requires authoritative reload"),
        })
    }

    fn send(
        &mut self,
        connection: ConnectionRef,
        control: Control,
        budget: ControlBudget,
    ) -> Result<Option<RelayStep>> {
        let kind = control_kind(&control);
        let probe = matches!(control, Control::ProbeAck(_));
        let flow = if let Control::Grant(grant) = &control {
            if self
                .relay
                .delivery_window(grant.flow, Counts::ZERO)
                .is_none()
            {
                return Ok(None);
            }
            tracing::trace!(event = "delivery_credit_issued", share = ?self.identity.share,
                ?connection, flow = ?grant.flow, credit = ?grant.credit);
            Some(grant.flow)
        } else {
            None
        };
        let bytes = self.encode(control)?;
        let send_result = match (self.ports.get(&connection), budget) {
            (Some(writer), _) if probe => writer.probe(bytes),
            (Some(writer), ControlBudget::ReplenishmentGrant) => writer.grant(bytes),
            (Some(writer), ControlBudget::Protocol) => writer.control(bytes),
            (None, _) => Err(anyhow!("connection port unavailable")),
        };
        match send_result {
            Ok(()) => {
                if let Some(flow) = flow {
                    self.windows.track(flow);
                }
                Ok(None)
            }
            Err(error) => {
                tracing::warn!(
                    event = "control_writer_unavailable",
                    share = ?self.identity.share,
                    ?connection,
                    control = kind,
                    ?budget,
                    %error
                );
                self.ports.remove(&connection);
                Ok(Some(self.relay.handle(
                    Input::Disconnected(connection),
                    self.environment.now(),
                )))
            }
        }
    }

    fn persist(&mut self, work: Work) -> Result<()> {
        ensure!(
            self.commit.is_none(),
            "kernel issued concurrent storage obligations"
        );
        let store = self.store.clone();
        let share = self.identity.share;
        tracing::debug!(event = "storage_started", ?share, work = work.id.sequence(),
            incarnation = ?work.id.incarnation());
        self.commit = Some(self.generation.spawn_blocking(move || {
            let result = store.execute(share, &work.operation);
            tracing::debug!(event = "storage_finished", ?share, work = work.id.sequence(),
                incarnation = ?work.id.incarnation(), complete = result.is_ok());
            (work.id, result)
        }));
        Ok(())
    }

    fn encode(&self, control: Control) -> Result<Vec<u8>> {
        Ok(match control {
            Control::Challenge(bytes) => bytes,
            Control::Error(error) => error.encode().to_vec(),
            Control::Registered(frame) => frame.encode().to_vec(),
            Control::Stopped(frame) => frame.encode().to_vec(),
            Control::ProbeAck(frame) => frame.encode().to_vec(),
            Control::Grant(grant) => grant.encode()?.to_vec(),
            Control::Settlement(notice) => notice.encode().to_vec(),
            Control::Descriptor { session, record } => {
                let authority = self
                    .authority
                    .as_ref()
                    .ok_or_else(|| anyhow!("descriptor authority missing"))?;
                ensure!(
                    authority.record() == *record,
                    "descriptor authority changed"
                );
                let descriptor = authority
                    .descriptor()
                    .ok_or_else(|| anyhow!("committed descriptor missing"))?;
                tracing::debug!(event = "session_descriptor_issued", share = ?self.identity.share, ?session);
                encode_descriptor(session.wire_id(), descriptor)?
            }
        })
    }
}

const fn control_kind(control: &Control) -> &'static str {
    match control {
        Control::Challenge(_) => "challenge",
        Control::Error(_) => "error",
        Control::Registered(_) => "registered",
        Control::Descriptor { .. } => "descriptor",
        Control::Grant(_) => "grant",
        Control::ProbeAck(_) => "probe_ack",
        Control::Settlement(_) => "settlement",
        Control::Stopped(_) => "stopped",
    }
}
