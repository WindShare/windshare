use super::{TICK, WritePermit, WriteWindow};
use std::{collections::VecDeque, sync::Arc, time::Duration};
use tokio::{sync::Notify, time::Instant};
use windshare_relay_access::AccountId;

/// The Arc stays alive while any lane can refer to this destination.
#[derive(Clone, Copy, Eq, PartialEq, Ord, PartialOrd)]
pub(super) struct WriterId(usize);

impl From<&WriteWindow> for WriterId {
    fn from(window: &WriteWindow) -> Self {
        Self(std::ptr::from_ref(window).addr())
    }
}

pub(super) struct Grant {
    pub(super) lane: u64,
    bytes: u64,
    pub(super) issued: Instant,
    // Captured at grant time so a quota refresh while queued cannot promote a
    // Standard or Lowest allocation into priority service.
    pub(super) priority_account: Option<AccountId>,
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

    pub(super) fn recent_grant(&self, lane: u64, now: Instant, window: Duration) -> bool {
        self.grants
            .iter()
            .any(|g| g.lane == lane && now.duration_since(g.issued) < window)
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
        bytes: u64,
        issued: Instant,
        priority_account: Option<AccountId>,
    ) {
        self.grants.push_back(Grant {
            lane,
            bytes,
            issued,
            priority_account,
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
