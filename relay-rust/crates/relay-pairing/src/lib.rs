//! One binary message per frame. Hosts supply time, socket identities, verified grants,
//! fresh random tokens and attempt IDs. Neither the service nor its hibernation
//! records need to retain any of the forwarded WSP bodies.

#![no_std]

extern crate alloc;

mod admission;
mod command;
mod decode;
mod dirty;
mod encode;
#[cfg(any(test, feature = "hibernation"))]
pub mod hibernation;
mod rate;
mod routing;
mod service;
mod traffic;

pub use admission::{Anonymous, Grant, Policy, Quotas};
pub use command::{Command, InputBudget, PrepareError};
pub use rate::Denial;
pub use routing::Socket;
pub use service::Service;
pub use traffic::{Event, Frame, SOCKET_FRAMES};
pub use windshare_relay_access::source::SourceBucket;

use core::{
    fmt,
    num::{NonZeroU16, NonZeroU32},
};

const VERSION: u8 = 1;
const SLOT_BYTES: usize = 3;
const TOKEN_BYTES: usize = 32;
const ATTEMPT_BYTES: usize = 16;
const ROUTE_BYTES: usize = SLOT_BYTES + TOKEN_BYTES + ATTEMPT_BYTES;
const HEADER_BYTES: usize = 2;
const TAG_BYTES: usize = 32;
const RECOVERY_BYTES: usize = 4 + TAG_BYTES;
const DELIVERY_OVERHEAD: usize = TAG_BYTES + 12 + 16;
const MAX_PORTABLE_BYTES: usize = 16 << 10;
const MAX_DELIVERY: usize = DELIVERY_OVERHEAD + MAX_PORTABLE_BYTES;

pub const MAX_SENDER_COMMAND: usize = HEADER_BYTES + ROUTE_BYTES + MAX_DELIVERY;
pub const MAX_JOIN_COMMAND: usize = HEADER_BYTES + RECOVERY_BYTES;
pub const SLOT_COUNT: u16 = 1000;

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum Error {
    Connection(Denial),
    Forbidden,
    DuplicateSocket,
    UnknownSocket,
    Closing,
    WrongRole,
    OutOfOrder,
    Backpressure(Socket),
}

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub struct InvalidFrame;

#[derive(Clone, Copy, Debug, Eq, PartialEq, Ord, PartialOrd)]
#[cfg_attr(
    any(test, feature = "hibernation"),
    derive(serde::Deserialize, serde::Serialize),
    serde(try_from = "u16")
)]
pub struct Slot(u16);

impl Slot {
    pub fn new(value: u16) -> Option<Self> {
        (value < SLOT_COUNT).then_some(Self(value))
    }
    pub fn index(self) -> u16 {
        self.0
    }
}

#[derive(Clone, Copy, Eq, PartialEq)]
pub struct Token([u8; TOKEN_BYTES]);

impl Token {
    pub fn new(random: [u8; TOKEN_BYTES]) -> Option<Self> {
        (random != [0; TOKEN_BYTES]).then_some(Self(random))
    }
}

impl fmt::Debug for Token {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str("[pairing token]")
    }
}

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub struct Lease {
    pub slot: Slot,
    pub token: Token,
}

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
#[cfg_attr(
    any(test, feature = "hibernation"),
    derive(serde::Deserialize, serde::Serialize),
    serde(try_from = "[u8; ATTEMPT_BYTES]")
)]
pub struct AttemptId([u8; ATTEMPT_BYTES]);

impl AttemptId {
    pub fn new(random: [u8; ATTEMPT_BYTES]) -> Option<Self> {
        (random != [0; ATTEMPT_BYTES]).then_some(Self(random))
    }
}

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub struct Route {
    pub lease: Lease,
    pub attempt: AttemptId,
}

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
#[cfg_attr(
    any(test, feature = "hibernation"),
    derive(serde::Deserialize, serde::Serialize)
)]
pub enum Mode {
    Single,
    Reusable,
}

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
#[repr(u8)]
pub enum Refusal {
    Unavailable = 1,
    Busy = 2,
    RateLimited = 3,
}

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
#[repr(u8)]
pub enum Rejection {
    LeaseLost = 1,
    Full = 2,
    Forbidden = 3,
    GenerationMismatch = 4,
    Throttled = 5,
}

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum Control {
    Register(Mode),
    Activate(Lease),
    Renew(Lease),
    Resume(Lease, NonZeroU32),
    Release(Lease),
}

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum Reply {
    Reserved(Lease),
    Live { ttl_seconds: NonZeroU16 },
    Released,
    Rejected(Rejection),
}

#[derive(Clone, Copy, Eq, PartialEq)]
pub enum SenderCommand<'a> {
    Control(NonZeroU32, Control),
    Routed(Route, Response<'a>),
}

#[derive(Clone, Copy, Eq, PartialEq)]
pub enum Response<'a> {
    Answer(&'a [u8; 32]),
    Deliver(Delivery<'a>),
    SupplyProof(&'a [u8; TAG_BYTES]),
    Refuse(Refusal),
    Finish,
}

#[derive(Clone, Copy, Eq, PartialEq)]
pub enum JoinCommand<'a> {
    Join(Slot, &'a [u8; 32]),
    Rejoin(Slot, AttemptId),
    Prove(&'a [u8; TAG_BYTES]),
    Recover(Recovery<'a>),
    Acknowledge(&'a [u8; TAG_BYTES]),
}

// Only a bounded, decoded body can be forwarded. Deliberately omit Debug
// on all payload-bearing types, including failure paths.
#[derive(Clone, Copy, Eq, PartialEq)]
pub struct Delivery<'a>(&'a [u8]);

#[derive(Clone, Copy, Eq, PartialEq)]
pub struct Recovery<'a>(&'a [u8; RECOVERY_BYTES]);

#[derive(Clone, Copy, Eq, PartialEq)]
pub enum SenderEvent<'a> {
    Incoming(&'a [u8; 32]),
    Proof(&'a [u8; TAG_BYTES]),
    Departed,
    Reconnecting,
    Request(Recovery<'a>),
    Receipt(&'a [u8; TAG_BYTES]),
}

#[derive(Clone, Copy, Eq, PartialEq)]
pub enum JoinEvent<'a> {
    Answered(AttemptId, &'a [u8; 32]),
    Delivered(Delivery<'a>),
    RecoveryProof(&'a [u8; TAG_BYTES]),
    Refused(Refusal),
}

#[cfg(test)]
#[path = "wire_tests.rs"]
mod tests;
