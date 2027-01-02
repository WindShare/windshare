use crate::{AttemptId, Refusal, Rejection, Socket, rate::Meter};
use alloc::{collections::BTreeMap, vec::Vec};
use core::{num::NonZeroU32, time::Duration};

const SECOND: Duration = Duration::from_secs(1);
const MAX_QUEUED: usize = 4 << 20;
const SOCKET_QUEUE: usize = 64 << 10;
pub const SOCKET_FRAMES: usize = 32;
const BYTES_PER_SECOND: u32 = 8 << 20;
const SOCKET_BYTES_PER_SECOND: u32 = 256 << 10;

/// Safe to trace alongside the socket and operation, even on refusal.
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum Event {
    Control(NonZeroU32, Result<(), Rejection>),
    Forwarded(AttemptId),
    Refused(Refusal),
}

/// The host owns the encoded payload. Keep the frame until the write
/// completes, or discard the entire queue on disconnect.
#[must_use]
pub struct Frame {
    socket: Socket,
    event: Event,
    bytes: Vec<u8>,
}

impl Frame {
    pub fn socket(&self) -> Socket {
        self.socket
    }

    pub fn bytes(&self) -> &[u8] {
        &self.bytes
    }

    pub fn event(&self) -> Event {
        self.event
    }
}

#[derive(Default, Clone, Copy)]
struct Budget {
    pending: usize,
    rate: Meter,
}

impl Budget {
    fn charge(&mut self, now: Duration, bytes: usize, capacity: usize, rate: u32) -> bool {
        let cost = Duration::from_nanos((bytes as u64 * 1_000_000_000).div_ceil(u64::from(rate)));
        if self.pending + bytes > capacity || !self.rate.take(now, cost, SECOND) {
            return false;
        }
        self.pending += bytes;
        true
    }
}

#[derive(Default, Clone, Copy)]
struct Writer {
    frames: usize,
    budget: Budget,
}

#[derive(Default)]
pub struct Traffic {
    writers: BTreeMap<Socket, Writer>,
    global: Budget,
}

impl Traffic {
    #[cfg(any(test, feature = "hibernation"))]
    pub(crate) fn pending(&self) -> bool {
        self.global.pending != 0
    }

    // Probe on a copy before committing a transition. Only a successfully
    // queued message consumes bandwidth, and completion refunds only space.
    fn preview(&self, now: Duration, socket: Socket, bytes: usize) -> Option<(Budget, Writer)> {
        let mut global = self.global;
        let mut writer = self.writers.get(&socket).copied().unwrap_or_default();
        if writer.frames >= SOCKET_FRAMES
            || !writer
                .budget
                .charge(now, bytes, SOCKET_QUEUE, SOCKET_BYTES_PER_SECOND)
            || !global.charge(now, bytes, MAX_QUEUED, BYTES_PER_SECOND)
        {
            return None;
        }
        writer.frames += 1;
        Some((global, writer))
    }

    pub(crate) fn available(&self, now: Duration, socket: Socket, bound: usize) -> bool {
        self.preview(now, socket, bound).is_some()
    }

    pub(crate) fn queue(
        &mut self,
        now: Duration,
        socket: Socket,
        event: Event,
        bytes: Vec<u8>,
    ) -> Option<Frame> {
        let (global, writer) = self.preview(now, socket, bytes.len())?;
        self.global = global;
        self.writers.insert(socket, writer);
        Some(Frame {
            socket,
            event,
            bytes,
        })
    }

    #[expect(
        clippy::needless_pass_by_value,
        reason = "a write can only refund queue space once"
    )]
    pub(crate) fn complete(&mut self, frame: Frame) {
        if let Some(writer) = self.writers.get_mut(&frame.socket) {
            writer.frames -= 1;
            writer.budget.pending -= frame.bytes.len();
            self.global.pending -= frame.bytes.len();
        }
    }

    pub(crate) fn disconnect(&mut self, socket: Socket) {
        if let Some(writer) = self.writers.remove(&socket) {
            self.global.pending -= writer.budget.pending;
        }
    }
}

#[cfg(test)]
#[path = "traffic_tests.rs"]
mod tests;
