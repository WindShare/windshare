use super::ConnectionLimits;
use std::ops::{Index, IndexMut};
use windshare_relay_core::identifiers::ShareId;

// Keep the single operator-defined public ceiling, including receivers.
// A small node must still have room for a sender and its first recipient.
const RECEIVER_RESERVE_DIVISOR: usize = 4;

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
pub(super) enum Slot {
    Control,
    Stop,
    Sender(ShareId),
    Receiver,
}

impl Slot {
    pub(super) const fn pool(self) -> Pool {
        match self {
            Self::Control | Self::Stop => Pool::Control,
            Self::Sender(_) => Pool::Sender,
            Self::Receiver => Pool::Receiver,
        }
    }
}

#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub(super) struct Usage {
    pub(super) senders: usize,
    pub(super) receivers: usize,
    pub(super) controls: usize,
}

impl Usage {
    pub(super) fn threshold(
        self,
        pool: Pool,
        ceiling: usize,
        public_sender_overlaps: usize,
    ) -> usize {
        if ceiling == usize::MAX {
            return usize::MAX;
        }
        match pool {
            Pool::Control => usize::MAX,
            Pool::Sender => ceiling.saturating_sub(self.receivers.max(receiver_reserve(ceiling))),
            // A brief overlapping sender replacement must not erode the reserved
            // receiver headroom while the displaced sender socket finishes closing.
            Pool::Receiver => {
                ceiling.saturating_sub(self.senders.saturating_sub(public_sender_overlaps))
            }
        }
    }
}

impl Index<Pool> for Usage {
    type Output = usize;
    fn index(&self, pool: Pool) -> &Self::Output {
        match pool {
            Pool::Control => &self.controls,
            Pool::Sender => &self.senders,
            Pool::Receiver => &self.receivers,
        }
    }
}

impl IndexMut<Pool> for Usage {
    fn index_mut(&mut self, pool: Pool) -> &mut Self::Output {
        match pool {
            Pool::Control => &mut self.controls,
            Pool::Sender => &mut self.senders,
            Pool::Receiver => &mut self.receivers,
        }
    }
}
