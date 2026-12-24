use super::{CapacityTier, ConnectionLimits};
use std::ops::{Index, IndexMut};

// Keep the single operator-defined public ceiling, including receivers.
// A small node must still have room for a sender and its first recipient.
pub const RECEIVER_RESERVE_DIVISOR: usize = 4;

pub(super) const fn receiver_reserve(ceiling: usize) -> usize {
    if ceiling < 2 {
        0
    } else {
        ceiling.div_ceil(RECEIVER_RESERVE_DIVISOR)
    }
}

pub(super) const fn public_sender_limit(ceiling: usize) -> usize {
    ceiling.saturating_sub(receiver_reserve(ceiling))
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Pool {
    Control,
    Sender,
    Receiver,
}

impl Pool {
    pub(super) const fn limits(self, limits: ConnectionLimits) -> (usize, usize) {
        match self {
            Self::Control => (limits.controls, limits.controls_per_source),
            Self::Sender => (limits.senders, limits.senders_per_source),
            Self::Receiver => (limits.receivers, limits.receivers_per_source),
        }
    }
}

#[derive(Clone, Copy, Debug)]
pub(super) struct Slot {
    pub(super) pool: Pool,
    pub(super) tier: CapacityTier,
}

#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub(super) struct Pools<T> {
    pub(super) senders: T,
    pub(super) receivers: T,
    pub(super) controls: T,
}

pub(super) type Usage = Pools<usize>;

impl Usage {
    pub(super) fn threshold(self, pool: Pool, ceiling: usize) -> usize {
        if ceiling == usize::MAX {
            return usize::MAX;
        }
        match pool {
            Pool::Control => usize::MAX,
            Pool::Sender => ceiling.saturating_sub(self.receivers.max(receiver_reserve(ceiling))),
            // `public.senders` tracks formal public senders only (transient handover
            // overlaps are accounted separately), so reserved receiver headroom stays intact.
            Pool::Receiver => ceiling.saturating_sub(self.senders),
        }
    }
}

impl<T> Index<Pool> for Pools<T> {
    type Output = T;
    fn index(&self, pool: Pool) -> &Self::Output {
        match pool {
            Pool::Control => &self.controls,
            Pool::Sender => &self.senders,
            Pool::Receiver => &self.receivers,
        }
    }
}

impl<T> IndexMut<Pool> for Pools<T> {
    fn index_mut(&mut self, pool: Pool) -> &mut Self::Output {
        match pool {
            Pool::Control => &mut self.controls,
            Pool::Sender => &mut self.senders,
            Pool::Receiver => &mut self.receivers,
        }
    }
}
