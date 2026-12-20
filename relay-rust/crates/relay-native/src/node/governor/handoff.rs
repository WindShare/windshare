use super::{TICK, WritePermit, WriteWindow};
use std::{collections::VecDeque, sync::Arc};
use tokio::{sync::Notify, time::Instant};
use windshare_relay_access::{AccountId, Attribution, Issuer, entitlement::Class};

/// The Arc stays alive while any lane can refer to this destination.
#[derive(Clone, Copy, Eq, PartialEq, Ord, PartialOrd)]
pub(super) struct WriterId(usize);

impl From<&WriteWindow> for WriterId {
    fn from(window: &WriteWindow) -> Self {
        Self(std::ptr::from_ref(window).addr())
    }
}

/// Capture eligibility when bandwidth is reserved. A quota refresh before
/// the actor runs cannot promote an old standard turn to priority service.
#[derive(Clone, Copy)]
pub(super) enum Eligibility {
    Unmetered,
    Public,
    Priority(AccountId),
}

impl Eligibility {
    pub(super) fn classify(
        class: Class,
        attribution: Attribution,
        reporting: Option<Issuer>,
    ) -> Self {
        let Some(reporting) = reporting else {
            return Self::Unmetered;
        };
        match (class, attribution) {
            (Class::Owner, _) => Self::Unmetered,
            (
                Class::Priority,
                Attribution::Account {
                    issuer, account, ..
                },
            ) if issuer == reporting => Self::Priority(account),
            _ => Self::Public,
        }
    }
}

pub(super) struct Grant {
    pub(super) lane: u64,
    pub(super) eligibility: Eligibility,
    bytes: u64,
    pub(super) issued: Instant,
}

pub(super) struct Destination {
    pub(super) window: Arc<WriteWindow>,
    pub(super) wake: Arc<Notify>,
    pub(super) residents: usize,
    grants: VecDeque<Grant>,
}

impl Destination {
    pub(super) const fn new(window: Arc<WriteWindow>, wake: Arc<Notify>) -> Self {
        Self {
            window,
            wake,
            residents: 0,
            grants: VecDeque::new(),
        }
    }

    /// Unclaimed grants mean the actor has not handed the frames to the socket
    /// yet. Preserve its turn for one refill interval, even with a large burst.
    pub(super) fn awaiting_actor(&self, now: Instant) -> bool {
        self.grants
            .front()
            .is_some_and(|g| now.duration_since(g.issued) < TICK)
    }

    pub(super) fn fits(&self, bytes: u64) -> bool {
        // Only the destination actor can consume a slot. Count its outstanding
        // promises as well as frames already handed to the socket.
        let promised_bytes: u64 = self.grants.iter().map(|grant| grant.bytes).sum();
        self.window
            .fits(self.grants.len() + 1, promised_bytes + bytes)
    }

    pub(super) fn grant(
        &mut self,
        lane: u64,
        eligibility: Eligibility,
        bytes: u64,
        issued: Instant,
    ) {
        self.grants.push_back(Grant {
            lane,
            eligibility,
            bytes,
            issued,
        });
    }

    pub(super) fn take(&mut self) -> Option<(Grant, WritePermit)> {
        let grant = self.grants.pop_front()?;
        let permit = self
            .window
            .reserve(grant.bytes)
            .expect("promised writer capacity");
        Some((grant, permit))
    }

    pub(super) fn discard(&mut self, lane: u64) {
        let previous = self.grants.len();
        self.grants.retain(|g| g.lane != lane);
        if previous != self.grants.len() {
            self.wake.notify_one();
        }
    }

    pub(super) fn reset(&mut self) {
        self.grants.clear();
        if self
            .window
            .scheduled
            .swap(false, std::sync::atomic::Ordering::Relaxed)
        {
            self.wake.notify_one();
        }
    }
}
