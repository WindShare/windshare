use super::metrics::Metrics;
use crate::environment::Trace;
use windshare_relay_core::{
    identifiers::ShareId,
    lifecycle::{ObservedEvent, Phase},
    observation::{Observation, Observer},
    sessions::{Decision, SessionKey},
};

pub struct NodeTrace {
    metrics: Metrics,
    registration: Option<ShareId>,
    sessions: Vec<SessionKey>,
}

impl NodeTrace {
    pub const fn new(metrics: Metrics) -> Self {
        Self {
            metrics,
            registration: None,
            sessions: Vec::new(),
        }
    }

    fn retire_registration(&mut self) {
        if let Some(share) = self.registration.take() {
            self.metrics.registrations().remove(share);
        }
    }

    fn phase_changed(&mut self, share: ShareId, phase: Phase) {
        match phase {
            Phase::Published => {
                self.metrics.registrations().publish(share);
                self.registration = Some(share);
            }
            Phase::Grace | Phase::Activating => {
                if let Some(registered) = self.registration {
                    self.metrics.registrations().suspend(registered);
                }
            }
            Phase::Vacant | Phase::Stopping | Phase::Stopped => self.retire_registration(),
            Phase::Reserved => {}
        }
    }

    fn activate(&mut self, key: SessionKey) {
        if self.sessions.contains(&key) {
            return;
        }
        self.metrics.begin(key);
        if self.sessions.is_empty() {
            self.metrics.registrations().activate(key.share());
        }
        self.sessions.push(key);
    }

    fn retire(&mut self, key: SessionKey) {
        // A JOIN that never reached sender confirmation can also retire.
        let Some(index) = self.sessions.iter().position(|session| *session == key) else {
            return;
        };
        self.sessions.swap_remove(index);
        self.metrics.end(key);
        if self.sessions.is_empty() {
            self.metrics.registrations().last_session_ended(key.share());
        }
    }
}

impl Observer for NodeTrace {
    fn observe(&mut self, observation: Observation) {
        match observation {
            Observation::Lifecycle(value)
                if value.before != value.after || value.event == ObservedEvent::Restore =>
            {
                self.phase_changed(value.share, value.after);
            }
            Observation::Session(value) => match value.decision {
                Decision::Active => self.activate(value.session),
                Decision::Retired(_) => self.retire(value.session),
                _ => {}
            },
            Observation::Relay { decision, .. } if decision.is_admission_refusal() => {
                self.metrics.admission_refused();
            }
            Observation::Delivery(value)
                if matches!(
                    value.decision,
                    windshare_relay_core::flow::Decision::Refused(_)
                ) =>
            {
                self.metrics.queue_refused();
            }
            _ => {}
        }
        Trace.observe(observation);
    }
}

impl Drop for NodeTrace {
    fn drop(&mut self) {
        self.retire_registration();
        for key in self.sessions.drain(..) {
            self.metrics.end(key);
        }
    }
}

#[cfg(test)]
#[path = "trace_tests.rs"]
mod tests;
