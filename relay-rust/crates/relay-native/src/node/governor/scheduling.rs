use super::contention::{Candidates, Episodes, Pressure, Sample};
use super::handoff::{Allocation, Destination, Turn, WriterId};
use super::pacing::CATCH_UP_WINDOW;
use super::priority_ledger::{AuthorityBaseline, PriorityLedger};
use super::{
    Bandwidth, ClassChanges, Key, MAX_FRAME, MAX_SESSIONS, PrioritySpan, Reclassification, Service,
    TICK, WritePermit, WriteWindow,
};
use crate::config::SUBMITTED_DATA_FRAMES;
use std::sync::atomic::Ordering;
use std::{
    collections::{BTreeMap, BTreeSet, VecDeque},
    sync::Arc,
};
use tokio::{sync::Notify, time::Instant};
use windshare_relay_access::{
    Attribution, Issuer,
    entitlement::Class,
    governor::{Demand, Scheduler},
};

enum Unavailable {
    Writer(Key),
    Bandwidth(u64),
    Handoff { saturated: bool },
}

struct Lane {
    session: Key,
    attribution: Attribution,
    class: Class,
    writer: WriterId,
    heads: VecDeque<u64>,
    unclaimed: usize,
    participation: Option<Participation>,
    queued: bool,
}

/// A reserved slot can span several refills before its actor gets CPU time.
/// Cap that evidence at the same backlog the pacer can catch up. Once the
/// actor takes the last grant only its short socket handoff remains.
struct Participation {
    issued: Instant,
    until: Instant,
}

impl Participation {
    fn reserved(issued: Instant) -> Self {
        Self {
            issued,
            until: issued + CATCH_UP_WINDOW,
        }
    }
}

impl Lane {
    fn is_active(&self) -> bool {
        !self.heads.is_empty() || self.unclaimed != 0
    }
}

#[derive(Default)]
struct Session {
    directions: VecDeque<u64>,
    residents: usize,
}

pub(super) struct State {
    scheduler: Scheduler<Key>,
    sessions: BTreeMap<Key, Session>,
    lanes: BTreeMap<u64, Lane>,
    // Lanes holding pending heads or unclaimed grants; keeps contention sampling
    // proportional to active traffic rather than all resident idle flows.
    active_lanes: BTreeSet<u64>,
    next_lane: u64,
    writers: BTreeMap<WriterId, Destination>,
    pub(super) pacing: Bandwidth,
    access: Option<Service>,
    classified: u64,
    class_revision: u64,
    settled_epoch: u64,
    candidates: Candidates,
    turns: PublicTurns,
    episodes: Episodes,
    pub(super) ledger: PriorityLedger,
    // Grants and closing tails share one buffer until the reporter takes ownership.
    pub(super) pending_priority: Vec<PrioritySpan>,
}

/// A poll with insufficient credit cannot tell whether a just-drained writer
/// has missed a turn. The next allocation can. Keep those writers out of the
/// scheduler's demand queue and retire their votes together on that boundary.
#[derive(Default)]
struct PublicTurns {
    current: Option<Turn>,
    drained: BTreeSet<u64>,
}

impl PublicTurns {
    fn allocate(&mut self, lane: &mut Lane, reporting: Option<Issuer>, now: Instant) -> Allocation {
        let Some(issuer) = reporting else {
            return Allocation::Unmetered(now);
        };
        let priority_account = match (lane.class, lane.attribution) {
            (Class::Owner, _) => return Allocation::Unmetered(now),
            (
                Class::Priority,
                Attribution::Account {
                    issuer: actual,
                    account,
                    ..
                },
            ) if issuer == actual => Some(account),
            _ => None,
        };
        let turn = self
            .current
            .map_or_else(|| Turn::first(now), |last| last.following(now));
        if !self.is_current(now) {
            self.drained.clear();
            self.current = Some(turn);
        }
        lane.participation = Some(Participation::reserved(now));
        Allocation::Public {
            turn,
            priority_account,
        }
    }

    fn is_current(&self, issued: Instant) -> bool {
        self.current.is_some_and(|turn| turn.issued == issued)
    }

    fn includes(&self, lane: &Lane, now: Instant) -> bool {
        lane.participation
            .as_ref()
            .is_some_and(|vote| self.is_current(vote.issued) || now < vote.until)
    }
}

impl State {
    pub(super) fn with_access(access: Service) -> Self {
        Self::build(Some(access))
    }

    #[cfg(test)]
    pub(super) fn new() -> Self {
        Self::build(None)
    }

    fn build(access: Option<Service>) -> Self {
        Self {
            scheduler: Scheduler::new(MAX_SESSIONS, MAX_FRAME),
            sessions: BTreeMap::new(),
            lanes: BTreeMap::new(),
            active_lanes: BTreeSet::new(),
            next_lane: 0,
            writers: BTreeMap::new(),
            pacing: Bandwidth::default(),
            access,
            classified: 0,
            class_revision: 0,
            settled_epoch: 0,
            candidates: Candidates::default(),
            turns: PublicTurns::default(),
            episodes: Episodes::new(TICK),
            ledger: PriorityLedger::default(),
            pending_priority: Vec::new(),
        }
    }

    pub(super) fn register(
        &mut self,
        session: Key,
        attribution: Attribution,
        class: Class,
        wake: Arc<Notify>,
        window: Arc<WriteWindow>,
    ) -> Option<u64> {
        if self.lanes.len() >= MAX_SESSIONS * 2
            || (self.sessions.len() >= MAX_SESSIONS && !self.sessions.contains_key(&session))
        {
            return None;
        }
        self.next_lane = self.next_lane.checked_add(1)?;
        let id = self.next_lane;
        let writer = WriterId::from(window.as_ref());
        self.writers
            .entry(writer)
            .or_insert_with(|| Destination::new(window, wake))
            .residents += 1;
        self.sessions.entry(session).or_default().residents += 1;
        self.lanes.insert(
            id,
            Lane {
                session,
                attribution,
                class,
                writer,
                heads: VecDeque::new(),
                unclaimed: 0,
                participation: None,
                queued: false,
            },
        );
        Some(id)
    }

    #[cfg(test)]
    pub(super) fn refresh_classes(&mut self, access: &Service, second: u64) -> ClassChanges {
        self.refresh_classes_at(access, 0, std::time::Duration::from_secs(second))
    }

    pub(super) fn refresh_classes_at(
        &mut self,
        access: &Service,
        settled_epoch: u64,
        utc: std::time::Duration,
    ) -> ClassChanges {
        let second = utc.as_secs();
        let revision = access.class_revision();
        if !self.ledger.take_change()
            && self.classified == second
            && self.class_revision == revision
            && self.settled_epoch == settled_epoch
        {
            return ClassChanges::default();
        }
        let mut changes = ClassChanges::default();
        if self.classified != second {
            changes.pruning = access.expire_quotas(second);
            self.ledger.expire(second);
        }
        let classify = access.classifier();
        for lane in self.lanes.values_mut() {
            let principal = lane.attribution.principal(lane.session.0);
            let decision = self
                .ledger
                .classify_at(classify(lane.attribution), settled_epoch, utc);
            lane.class = decision.class();
            if let Some(from) = self.scheduler.reclassify(principal, lane.class) {
                changes.reclassified.push(Reclassification {
                    principal,
                    from,
                    decision,
                    applied_at: second,
                });
            }
        }
        self.class_revision = revision;
        self.settled_epoch = settled_epoch;
        self.classified = second;
        changes
    }

    pub(super) fn offer(&mut self, id: u64, sizes: impl Iterator<Item = u64>, now: Instant) {
        let lane = self.lanes.get_mut(&id).expect("live lane");
        let was_active = lane.is_active();
        // Published frames stay in the actor FIFO until it takes their grants.
        let known = lane.unclaimed + lane.heads.len();
        lane.heads
            .extend(sizes.take(SUBMITTED_DATA_FRAMES + 1).skip(known));
        // More lookahead cannot change an already queued head or its position.
        if lane.queued || lane.heads.is_empty() {
            return;
        }
        if !was_active {
            self.turns.drained.remove(&id);
            self.active_lanes.insert(id);
        }
        self.writers[&lane.writer]
            .window
            .scheduled
            .store(true, Ordering::Relaxed);
        let session = lane.session;
        if self.enqueue(id, now) {
            self.publish_head(session);
        }
    }

    /// Returns true when the session has gained its first competing direction.
    fn enqueue(&mut self, id: u64, now: Instant) -> bool {
        let lane = self.lanes.get_mut(&id).expect("live lane");
        let destination = &self.writers[&lane.writer];
        // Mirror `grant_pending`: only paced lanes hold a scheduler turn during
        // actor handoff; unpaced and owner lanes compete only when writable.
        let paced = self.pacing.paced(lane.class);
        if !lane.heads.front().is_some_and(|&bytes| {
            destination.fits(bytes) || (paced && destination.awaiting_actor(now))
        }) {
            return false;
        }
        let directions = &mut self
            .sessions
            .get_mut(&lane.session)
            .expect("live session")
            .directions;
        lane.queued = true;
        directions.push_back(id);
        directions.len() == 1
    }

    fn publish_head(&mut self, session: Key) {
        if let Some(id) = self.sessions[&session].directions.front() {
            let lane = &self.lanes[id];
            let demand = Demand {
                principal: lane.attribution.principal(session.0),
                class: lane.class,
                bytes: lane.heads[0],
            };
            assert!(self.scheduler.request(session, demand));
        }
    }

    pub(super) fn grant_pending(
        &mut self,
        caller: Option<WriterId>,
        now: Instant,
        meter: Option<(Issuer, Sample)>,
    ) {
        let reporting = meter.map(|(issuer, _)| issuer);
        let mut public_reserved = false;
        let available = self.pacing.replenish(now);
        let mut remaining = available;
        let mut blocked_head = None;
        let pressure = loop {
            let result = self.scheduler.try_next(|session, class, bytes| {
                let id = self.sessions[&session].directions[0];
                let destination = &self.writers[&self.lanes[&id].writer];
                if !destination.fits(bytes) {
                    // Only hold the scheduler during actor handoff when pacing tokens are scarce;
                    // uncapped flows have no shared token budget to protect from head-of-line stalls.
                    return Err(
                        if remaining.paced(class) && destination.awaiting_actor(now) {
                            Unavailable::Handoff {
                                saturated: !remaining.fits(class, bytes),
                            }
                        } else {
                            Unavailable::Writer(session)
                        },
                    );
                }
                remaining
                    .reserve(class, bytes)
                    .then_some(())
                    .ok_or(Unavailable::Bandwidth(bytes))
            });
            let (session, granted_bytes) = match result {
                Ok(Some((session, bytes, ()))) => (session, Some(bytes)),
                Err(Unavailable::Writer(session)) => {
                    self.scheduler.withdraw(session);
                    (session, None)
                }
                // Full write windows can temporarily withdraw every head. They
                // may bridge a contest but cannot establish new saturation.
                Ok(None) if self.active_lanes.len() + self.turns.drained.len() <= 1 => {
                    break Pressure::Idle;
                }
                Err(Unavailable::Bandwidth(bytes)) => {
                    blocked_head = Some(bytes);
                    break Pressure::Saturated;
                }
                Err(Unavailable::Handoff { saturated: true }) => break Pressure::Saturated,
                Ok(None) | Err(Unavailable::Handoff { saturated: false }) => {
                    break if public_reserved {
                        Pressure::Refill {
                            remaining_bytes: remaining.public_bytes(),
                        }
                    } else {
                        Pressure::Handoff
                    };
                }
            };
            let id = self
                .sessions
                .get_mut(&session)
                .expect("ready session")
                .directions
                .pop_front()
                .expect("ready direction");
            let lane = self.lanes.get_mut(&id).expect("ready lane");
            lane.queued = false;
            if let Some(bytes) = granted_bytes {
                lane.heads.pop_front();
                lane.unclaimed += 1;
                debug_assert!(self.active_lanes.contains(&id));
                let writer = self
                    .writers
                    .get_mut(&lane.writer)
                    .expect("live destination");
                let allocation = self.turns.allocate(lane, reporting, now);
                public_reserved |= matches!(allocation, Allocation::Public { .. });
                writer.grant(id, bytes, allocation);
                if caller != Some(lane.writer) {
                    writer.wake.notify_one();
                }
                // Preserve the successor's service position before selecting again.
                self.enqueue(id, now);
            }
            self.publish_head(session);
        };
        self.pacing.charge(&available, &remaining);
        let Some((issuer, at)) = meter else {
            return;
        };
        // A single live lane cannot start a contest. A previous rotation or
        // an outstanding handoff still needs its closing observation.
        if self.active_lanes.len() + self.turns.drained.len() <= 1 && self.episodes.is_empty() {
            return;
        }
        let accounts = if self.episodes.needs_candidates(pressure, at.monotonic) {
            self.collect_candidates(issuer, now);
            self.candidates.accounts()
        } else {
            &[]
        };
        let pressure = match blocked_head {
            Some(bytes) if !accounts.is_empty() => {
                Pressure::Waiting(self.pacing.credit_wait(bytes))
            }
            _ => pressure,
        };
        self.episodes.schedule(
            at,
            pressure,
            accounts,
            &mut self.pending_priority,
            |span, output| debit_with_access(&mut self.ledger, self.access.as_ref(), span, output),
        );
    }

    fn collect_candidates(&mut self, issuer: Issuer, now: Instant) {
        self.candidates.clear();
        let mut consider = |lane: &Lane| {
            if self.turns.includes(lane, now)
                || lane
                    .heads
                    .front()
                    .is_some_and(|&bytes| self.writers[&lane.writer].fits(bytes))
            {
                self.candidates.add(
                    lane.attribution.principal(lane.session.0),
                    lane.class,
                    issuer,
                );
            }
        };
        // A fully busy node can scan the lanes directly, while even a large
        // idle population costs only the lookups for active flows.
        if self.active_lanes.len() == self.lanes.len() {
            self.lanes.values().for_each(consider);
        } else {
            for id in &self.active_lanes {
                consider(&self.lanes[id]);
            }
            if self.episodes.competing() {
                for id in &self.turns.drained {
                    consider(&self.lanes[id]);
                }
            }
        }
    }

    pub(super) fn close_contention(&mut self, at: Sample) {
        self.episodes.schedule(
            at,
            Pressure::Idle,
            &[],
            &mut self.pending_priority,
            |span, output| debit_with_access(&mut self.ledger, self.access.as_ref(), span, output),
        );
    }

    pub(super) fn checkpoint_priority(&mut self, at: Sample) -> Vec<PrioritySpan> {
        self.episodes
            .checkpoint(at, &mut self.pending_priority, |span, output| {
                debit_with_access(&mut self.ledger, self.access.as_ref(), span, output);
            });
        std::mem::take(&mut self.pending_priority)
    }

    #[cfg(test)]
    pub(super) fn debit_span(&mut self, span: PrioritySpan) {
        debit_with_access(
            &mut self.ledger,
            self.access.as_ref(),
            span,
            &mut self.pending_priority,
        );
    }

    pub(super) fn take(&mut self, writer: WriterId) -> Option<(u64, WritePermit)> {
        let destination = self.writers.get_mut(&writer)?;
        let (grant, permit) = destination.take()?;
        let id = grant.lane;
        let lane = self.lanes.get_mut(&id).expect("granted lane");
        debug_assert!(self.active_lanes.contains(&id));
        lane.unclaimed -= 1;
        let backlogged = lane.is_active();
        let handoff = match grant.allocation {
            Allocation::Unmetered(_) => None,
            Allocation::Public {
                turn,
                priority_account,
            } => self
                .episodes
                .claim(
                    turn,
                    priority_account,
                    backlogged,
                    &mut self.pending_priority,
                    |span, output| {
                        debit_with_access(&mut self.ledger, self.access.as_ref(), span, output);
                    },
                )
                .map(|until| Participation {
                    issued: turn.issued,
                    until,
                }),
        };
        // A FIFO claim cannot retire a later reservation still with the actor.
        if lane.unclaimed == 0 {
            lane.participation = handoff;
        }
        if !backlogged {
            if lane
                .participation
                .as_ref()
                .is_some_and(|vote| self.turns.is_current(vote.issued))
            {
                self.turns.drained.insert(id);
            } else {
                lane.participation = None;
            }
            self.active_lanes.remove(&id);
            if destination.residents == 1 {
                destination.window.scheduled.store(false, Ordering::Relaxed);
            }
        }
        Some((id, permit))
    }

    pub(super) const fn waiting(&self) -> bool {
        self.scheduler.pending() != 0
    }

    pub(super) fn reset(&mut self) {
        self.scheduler = Scheduler::new(MAX_SESSIONS, MAX_FRAME);
        self.active_lanes.clear();
        self.turns = PublicTurns::default();
        for session in self.sessions.values_mut() {
            session.directions.clear();
        }
        for lane in self.lanes.values_mut() {
            lane.heads.clear();
            lane.unclaimed = 0;
            lane.participation = None;
            lane.queued = false;
        }
        for destination in self.writers.values_mut() {
            destination.reset();
        }
    }

    /// Returns whether the removed lane could affect competition.
    pub(super) fn remove(&mut self, id: u64) -> bool {
        let lane = self.lanes.remove(&id).expect("live lane");
        let was_active = lane.is_active();
        let bridging = !was_active && self.turns.drained.remove(&id);
        if was_active {
            debug_assert!(self.active_lanes.contains(&id));
            self.active_lanes.remove(&id);
        } else {
            debug_assert!(!self.active_lanes.contains(&id));
        }
        let destination = self
            .writers
            .get_mut(&lane.writer)
            .expect("live destination");
        destination.discard(id);
        destination.residents -= 1;
        if destination.residents == 0 {
            destination.window.scheduled.store(false, Ordering::Relaxed);
            self.writers.remove(&lane.writer);
        }
        let session = self.sessions.get_mut(&lane.session).expect("live session");
        session.residents -= 1;
        if session.residents == 0 {
            self.sessions.remove(&lane.session);
            self.scheduler.cancel(lane.session);
        } else if lane.queued {
            let was_head = session.directions.front() == Some(&id);
            session.directions.retain(|other| *other != id);
            if was_head {
                self.scheduler.withdraw(lane.session);
                self.publish_head(lane.session);
            }
        }
        was_active || bridging
    }

    #[cfg(test)]
    pub(super) const fn active_lanes(&self) -> &BTreeSet<u64> {
        &self.active_lanes
    }

    #[cfg(test)]
    pub(super) fn is_bridging_handoff(&self, now: Instant) -> bool {
        self.episodes.needs_candidates(Pressure::Handoff, now)
    }

    #[cfg(test)]
    pub(super) fn lane_class(&self, id: u64) -> Class {
        self.lanes[&id].class
    }

    #[cfg(test)]
    pub(super) fn is_episode_active(&self, account: windshare_relay_access::AccountId) -> bool {
        self.episodes.is_active(account)
    }

    #[cfg(test)]
    pub(super) fn assert_active_lanes_consistent(&self) {
        let expected: BTreeSet<u64> = self
            .lanes
            .iter()
            .filter_map(|(&id, lane)| lane.is_active().then_some(id))
            .collect();
        assert_eq!(self.active_lanes, expected);
    }
}

fn debit_with_access(
    ledger: &mut PriorityLedger,
    access: Option<&Service>,
    span: PrioritySpan,
    output: &mut Vec<PrioritySpan>,
) {
    ledger.debit(span, output, |issuer, account, day, now| {
        let (version, remaining_seconds) = access?.priority_baseline(issuer, account, day, now)?;
        Some(AuthorityBaseline::from_seconds(version, remaining_seconds))
    });
}
