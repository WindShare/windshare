use super::{TICK, WritePermit, WriteWindow};
use std::{collections::VecDeque, sync::Arc};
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

/// A quota refresh while a grant is queued must not change which turn
/// it belongs to or promote a standard allocation to priority service.
pub(super) enum Allocation {
    Unmetered(Instant),
    Public {
        turn: Turn,
        priority_account: Option<AccountId>,
    },
}

impl Allocation {
    const fn issued(&self) -> Instant {
        match self {
            Self::Unmetered(issued) => *issued,
            Self::Public { turn, .. } => turn.issued,
        }
    }
}

/// A refill is one public turn, even when several destinations share it.
/// The predecessor is immutable while the grant waits in a writer's FIFO.
#[derive(Clone, Copy)]
pub(super) struct Turn {
    pub(super) issued: Instant,
    previous: Option<Instant>,
}

impl Turn {
    pub(super) fn has_predecessor_after(self, boundary: Instant) -> bool {
        self.previous.is_some_and(|previous| previous > boundary)
    }

    pub(super) const fn first(issued: Instant) -> Self {
        Self {
            issued,
            previous: None,
        }
    }

    pub(super) fn following(self, issued: Instant) -> Self {
        if self.issued == issued {
            self
        } else {
            Self {
                issued,
                previous: Some(self.issued),
            }
        }
    }
}

pub(super) struct Grant {
    pub(super) lane: u64,
    bytes: u64,
    pub(super) allocation: Allocation,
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
            .is_some_and(|g| now.duration_since(g.allocation.issued()) < TICK)
    }

    pub(super) fn fits(&self, bytes: u64) -> bool {
        // Only the destination actor can consume a slot. Count its outstanding
        // promises as well as frames already handed to the socket.
        let promised_bytes: u64 = self.grants.iter().map(|grant| grant.bytes).sum();
        self.window
            .fits(self.grants.len() + 1, promised_bytes + bytes)
    }

    pub(super) fn grant(&mut self, lane: u64, bytes: u64, allocation: Allocation) {
        self.grants.push_back(Grant {
            lane,
            bytes,
            allocation,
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
