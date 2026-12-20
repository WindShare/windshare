//! Node-wide pacing, with one fair scheduling identity for both session directions.
mod classification;
mod contention;
mod handoff;
mod pacing;
mod preemption;
mod priority_ledger;
mod scheduling;

use crate::connection::{WritePermit, WriteWindow};
use classification::{ClassChanges, Reclassification, SchedulingDecision};
use handoff::WriterId;
use scheduling::State;

use super::{
    access::Service,
    usage::{Collector, PrioritySpan},
};
use contention::Sample;
use pacing::Bandwidth;
use std::{
    sync::{
        Arc, Mutex,
        atomic::{AtomicBool, Ordering},
    },
    time::Duration,
};
use tokio::{sync::Notify, time::Instant};
#[cfg(test)]
use windshare_relay_access::entitlement::Class;
use windshare_relay_access::{AccountId, Attribution, Issuer, Principal, usage::UsageRecord};
use windshare_relay_core::{flow::FlowKey, sessions::SessionKey};

const TICK: Duration = Duration::from_millis(5);
const MAX_SESSIONS: usize = crate::config::MAX_RESIDENT_SHARES * crate::config::SHARE_MAX_SESSIONS;
const MAX_FRAME: u64 = windshare_relay_core::sessions::OpaqueHeader::MAX_ENCODED_BYTES as u64;

#[derive(Clone, Copy, Debug, Eq, PartialEq, Ord, PartialOrd)]
struct Key([u8; 12], [u8; 16], u64);

impl From<SessionKey> for Key {
    fn from(session: SessionKey) -> Self {
        let admission = session.admission();
        Self(
            *session.share().as_bytes(),
            *admission.incarnation().as_bytes(),
            admission.sequence().get(),
        )
    }
}

#[derive(Clone)]
pub struct Governor {
    state: Arc<Mutex<State>>,
    access: Service,
    usage: Collector,
    wake: Arc<Notify>,
    paced: Arc<AtomicBool>,
    // Track active preemption separately from static pacing so authority and
    // non-contributing nodes skip per-write owner attribution checks.
    preempting: Arc<AtomicBool>,
    egress: Arc<preemption::Egress>,
}

/// Its lifetime is the flow's queue lifetime, not a single packet's wait.
pub struct LaneLease {
    id: u64,
    governor: Governor,
}

impl Governor {
    pub fn new(access: Service, usage: Collector) -> Self {
        Self {
            state: Arc::new(Mutex::new(State::new())),
            access,
            usage,
            wake: Arc::default(),
            paced: Arc::default(),
            preempting: Arc::default(),
            egress: Arc::default(),
        }
    }

    pub(super) fn publish_capacity<T>(
        &self,
        bytes_per_second: Option<u64>,
        public_bytes_per_second: Option<u64>,
        host_uplink: Option<u64>,
        preempt_public: bool,
        publish_node: impl FnOnce() -> T,
    ) -> T {
        let mut state = self.state.lock().expect("governor");
        let now = Instant::now();
        let change = state.pacing.configure(
            bytes_per_second,
            public_bytes_per_second,
            host_uplink,
            preempt_public,
            now,
        );
        // A scheduler pass must see the new rate and its admission policy together.
        let result = publish_node();
        let effects = if change.changed {
            let effects = if change.governed {
                self.schedule_locked(&mut state, None, Sample::now(now), |_| {})
            } else {
                if self.usage.is_configured() {
                    state.close_contention(Sample::now(now));
                }
                state.reset();
                ClassChanges::default()
            };
            self.paced.store(change.governed, Ordering::Release);
            self.preempting.store(change.preempting, Ordering::Release);
            if state.waiting() {
                self.wake.notify_one();
            }
            effects
        } else {
            ClassChanges::default()
        };
        let exhausted = state.ledger.take_exhaustions();
        drop(state);
        log_effects(effects, exhausted);
        if change.changed {
            tracing::info!(
                event = "governor_capacity_changed",
                ?bytes_per_second,
                ?public_bytes_per_second,
                ?host_uplink,
                preemption_mode = change.preemption_mode,
            );
        }
        result
    }

    #[cfg(test)]
    pub(crate) fn exhaust_initial_public_credit(&self) {
        let mut state = self.state.lock().unwrap();
        let initial = state.pacing.replenish(Instant::now());
        let mut remaining = initial;
        assert!(remaining.reserve(Class::Lowest, MAX_FRAME));
        state.pacing.charge(&initial, &remaining);
    }

    #[cfg(test)]
    pub(super) fn capacity(&self) -> Option<u64> {
        self.state.lock().unwrap().pacing.node.capacity()
    }

    #[cfg(test)]
    pub(super) fn preemption_mode(&self) -> &'static str {
        self.state.lock().unwrap().pacing.preemption.mode_name()
    }

    pub(crate) fn record_egress(&self, owner: impl FnOnce() -> bool, bytes: u64) {
        if self.preempting.load(Ordering::Relaxed) {
            self.egress.record(owner(), bytes);
        }
    }

    pub(crate) fn register(
        &self,
        flow: FlowKey,
        attribution: Attribution,
        wake: Arc<Notify>,
        window: Arc<WriteWindow>,
    ) -> Option<LaneLease> {
        let mut state = self.state.lock().expect("governor");
        let policy = self.access.classifier()(attribution);
        let utc = Sample::now(Instant::now()).utc;
        let decision = state.ledger.classify_at(policy, utc);
        let key = Key::from(flow.session());
        let id = state.register(key, attribution, decision.class(), wake, window)?;
        drop(state);
        if let Principal::Account { issuer, account } = attribution.principal(key.0) {
            tracing::debug!(
                event = "governor_lane_registered",
                ?issuer, ?account, lane = id, applied_at = utc.as_secs(),
                authority_allowance = ?decision.authority_allowance(),
                effective_class = ?decision.class(),
                reason = decision.reason(),
            );
        }
        Some(LaneLease {
            id,
            governor: self.clone(),
        })
    }

    /// Advertise each flow's writable lookahead together, so the first flow
    /// visited by the actor cannot take bandwidth before its peers compete.
    pub(crate) fn take<'a, H, I>(
        &self,
        window: &WriteWindow,
        mut flows: I,
    ) -> Option<(usize, WritePermit)>
    where
        H: Iterator<Item = u64>,
        I: ExactSizeIterator<Item = (&'a LaneLease, H)> + Clone,
    {
        // With one local flow and no outstanding scheduled work, the socket is
        // the only bottleneck. The ordinary unpaced path takes no node-wide lock.
        if flows.len() == 1
            && !self.paced.load(Ordering::Acquire)
            && !window.scheduled.load(Ordering::Relaxed)
        {
            let bytes = flows.next()?.1.next()?;
            return window.reserve(bytes).map(|permit| (0, permit));
        }
        let mut state = self.state.lock().expect("governor");
        let sample = Sample::now(Instant::now());
        let preemption = state.pacing.observe_wire(&self.egress, sample.monotonic);
        let writer = WriterId::from(window);
        let was_waiting = state.waiting();
        let effects = self.schedule_locked(&mut state, Some(writer), sample, |state| {
            for (lane, sizes) in flows.clone() {
                state.offer(lane.id, sizes, sample.monotonic);
            }
        });
        let grant = state.take(writer).map(|(id, permit)| {
            (
                flows
                    .into_iter()
                    .position(|(lane, _)| lane.id == id)
                    .expect("destination owns its lanes"),
                permit,
            )
        });
        if !was_waiting && state.waiting() {
            self.wake.notify_one();
        }
        let exhausted = state.ledger.take_exhaustions();
        drop(state);
        log_effects(effects, exhausted);
        log_preemption(preemption);
        grant
    }

    // Refresh cached lane/scheduler classes before any caller demand updates or
    // grants so policy and quota transitions never schedule or meter stale classes.
    fn schedule_locked(
        &self,
        state: &mut State,
        caller: Option<WriterId>,
        sample: Sample,
        before_grant: impl FnOnce(&mut State),
    ) -> ClassChanges {
        let meter = self.usage.reporting_issuer().map(|issuer| {
            state.ledger.bind(issuer);
            (issuer, sample)
        });
        let changes = state.refresh_classes_at(&self.access, sample.utc);
        before_grant(state);
        state.grant_pending(caller, sample.monotonic, meter);
        changes
    }

    pub(super) fn checkpoint_priority(&self) {
        // Transfer ownership at the same lock boundary as each scheduling decision.
        // Publishing after unlocking on every grant lets a report overtake its tail.
        let spans = {
            let mut state = self.state.lock().expect("governor");
            let spans = state.checkpoint_priority(Sample::now(Instant::now()));
            let exhausted = state.ledger.take_exhaustions();
            drop(state);
            log_effects(ClassChanges::default(), exhausted);
            spans
        };
        if !spans.is_empty() {
            self.usage.record_priority(&spans);
        }
    }

    pub(super) fn dispatch_usage(
        &self,
        issuer: Issuer,
        slot: i64,
        seq: u64,
        records: &[UsageRecord],
    ) {
        let batch = priority_ledger::Dispatch::from_records(slot, seq, records);
        let effect = self
            .state
            .lock()
            .expect("governor")
            .ledger
            .dispatch(issuer, batch);
        effect.log(issuer);
    }

    pub(super) fn finish_usage(&self, issuer: Issuer, slot: i64) {
        let effect = self
            .state
            .lock()
            .expect("governor")
            .ledger
            .finish(issuer, slot);
        effect.log(issuer);
    }

    pub(super) fn apply_settlement(
        &self,
        update: super::access::AccessUpdate,
        now: u64,
        slot: i64,
    ) -> anyhow::Result<()> {
        let issuer = update.authority.generation.issuer;
        let mut state = self.state.lock().expect("governor");
        let applied = self.access.apply_access_update(update, now)?;
        let effect = state.ledger.finish(issuer, slot);
        drop(state);
        applied.log();
        effect.log(issuer);
        Ok(())
    }

    pub(super) fn apply_status(
        &self,
        update: super::access::AccessUpdate,
        now: u64,
        acknowledged_seq: u64,
        balances: Vec<(AccountId, u64)>,
    ) -> anyhow::Result<()> {
        // The scheduler must never see a newly reduced balance with the same
        // service still subtracted locally. Persistence already completed.
        let issuer = update.authority.generation.issuer;
        let mut state = self.state.lock().expect("governor");
        let applied = self.access.apply_access_update(update, now)?;
        let effect = state
            .ledger
            .observe_status(issuer, acknowledged_seq, balances);
        drop(state);
        applied.log();
        effect.log(issuer);
        Ok(())
    }

    pub async fn run(&self) {
        let mut tick = tokio::time::interval(TICK);
        tick.set_missed_tick_behavior(tokio::time::MissedTickBehavior::Skip);
        loop {
            if self.pump() {
                tick.tick().await;
            } else {
                self.wake.notified().await;
                tick.reset();
            }
        }
    }

    fn pump(&self) -> bool {
        let mut state = self.state.lock().expect("governor");
        let sample = Sample::now(Instant::now());
        let preemption = state.pacing.observe_wire(&self.egress, sample.monotonic);
        let effects = self.schedule_locked(&mut state, None, sample, |_| {});
        let waiting = state.waiting();
        let exhausted = state.ledger.take_exhaustions();
        drop(state);
        log_effects(effects, exhausted);
        log_preemption(preemption);
        waiting
    }
}

fn log_preemption(transition: Option<preemption::Transition>) {
    if let Some(transition) = transition {
        tracing::debug!(
            event = "owner_preemption",
            mode = transition.mode,
            previous_phase = transition.previous_phase,
            phase = transition.phase,
            owner_bytes_per_second = transition.owner_bytes_per_second,
            public_bytes_per_second = transition.public_bytes_per_second,
            previous = transition.previous_limit,
            public_limit = transition.public_limit,
        );
    }
}

fn log_effects(effects: ClassChanges, exhausted: Vec<priority_ledger::Exhaustion>) {
    effects.pruning.log();
    for effect in effects.reclassified {
        effect.log();
    }
    for event in exhausted {
        event.log();
    }
}

impl Drop for LaneLease {
    fn drop(&mut self) {
        let mut state = self.governor.state.lock().expect("governor");
        let was_active = state.remove(self.id);
        let effects = if was_active && self.governor.usage.is_configured() {
            // Only an active lane could hold a grant, scheduler demand, or
            // contention vote. Re-evaluate remaining writers without
            // disrupting unrelated episodes when an idle lane closes.
            self.governor
                .schedule_locked(&mut state, None, Sample::now(Instant::now()), |_| {})
        } else {
            ClassChanges::default()
        };
        let exhausted = state.ledger.take_exhaustions();
        drop(state);
        log_effects(effects, exhausted);
    }
}

#[cfg(test)]
#[path = "governor/saturation_tests.rs"]
mod saturation_tests;

#[cfg(test)]
#[path = "governor/governor_tests.rs"]
mod tests;

#[cfg(test)]
#[path = "governor/service_tests.rs"]
mod service_tests;
