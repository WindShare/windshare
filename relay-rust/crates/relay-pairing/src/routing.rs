//! Single-shard decisions after host admission.
//!
//! Socket IDs are unique for the lifetime of the shard.
//! Time is absolute, including across sleep.
//! Hosts serialize commands per socket and enqueue close obligations in order.
mod attempt;
use crate::{
    AttemptId, Control, JoinCommand, JoinEvent, Lease, Mode, Refusal, Rejection, Reply, Response,
    Route, SLOT_COUNT, SenderEvent, Slot, Token,
};
use alloc::collections::BTreeMap;
use attempt::Attempts;
use core::{
    num::{NonZeroU16, NonZeroU32},
    time::Duration,
};

const RESERVATION: Duration = Duration::from_secs(30);
const SINGLE_WINDOW: Duration = Duration::from_secs(120);
const TTL_SECONDS: NonZeroU16 = NonZeroU16::new(45).unwrap();
const TTL: Duration = Duration::from_secs(TTL_SECONDS.get() as u64);

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub struct Socket(pub u64);

/// Assigned by the admission layer. Anonymous senders share a namespace
/// and must still prove possession of the original random lease token.
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub struct Principal(pub u64);

pub struct Sender {
    socket: Socket,
    principal: Principal,
    latest: u32,
}

impl Sender {
    pub fn new(socket: Socket, principal: Principal) -> Self {
        Self {
            socket,
            principal,
            latest: 0,
        }
    }
}

pub struct Receiver {
    socket: Socket,
    route: Option<Route>,
}

impl Receiver {
    pub fn new(socket: Socket) -> Self {
        Self {
            socket,
            route: None,
        }
    }
}

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub struct OutOfOrder;

#[must_use]
pub struct Forward<'a> {
    pub sender: Socket,
    pub route: Route,
    pub event: SenderEvent<'a>,
}

#[must_use]
pub enum Outcome<'a> {
    Send(Socket, JoinEvent<'a>),
    Finished,
}

enum Binding {
    Reserved(Socket, Mode),
    Active {
        sender: Option<Socket>,
        epoch: u32,
        lifetime: Lifetime,
    },
}

// The service cannot observe authentication. It can still stop a client
// renewing a single-use reservation indefinitely outside the reusable quota.
enum Lifetime {
    SingleUntil(Duration),
    Reusable,
}

impl Lifetime {
    fn activate(mode: Mode, now: Duration) -> Self {
        match mode {
            Mode::Single => Self::SingleUntil(now.saturating_add(SINGLE_WINDOW)),
            Mode::Reusable => Self::Reusable,
        }
    }
}

struct Record {
    lease: Lease,
    principal: Principal,
    expires: Duration,
    binding: Binding,
    attempts: Attempts,
}

impl Record {
    fn owner(&self) -> Option<Socket> {
        match self.binding {
            Binding::Reserved(socket, _) => Some(socket),
            Binding::Active { sender, .. } => sender,
        }
    }

    fn active(&self) -> Option<Socket> {
        match self.binding {
            Binding::Reserved(..) => None,
            Binding::Active { sender, .. } => sender,
        }
    }

    fn reusable(&self) -> bool {
        matches!(
            self.binding,
            Binding::Reserved(_, Mode::Reusable)
                | Binding::Active {
                    lifetime: Lifetime::Reusable,
                    ..
                }
        )
    }

    fn extend(&mut self, now: Duration) -> Reply {
        let mut until = now.saturating_add(TTL);
        if let Binding::Active {
            lifetime: Lifetime::SingleUntil(limit),
            ..
        } = self.binding
        {
            until = until.min(limit);
        }
        self.expires = until;
        let remaining = until.saturating_sub(now);
        // The wire uses whole seconds. Subsecond rounding never changes
        // the absolute deadline enforced by every service operation.
        let seconds = remaining.as_secs() + u64::from(remaining.subsec_nanos() != 0);
        let Some(ttl_seconds) = u16::try_from(seconds).ok().and_then(NonZeroU16::new) else {
            return Reply::Rejected(Rejection::LeaseLost);
        };
        Reply::Live { ttl_seconds }
    }
}

pub struct Shard<C> {
    slots: BTreeMap<Slot, Record>,
    reusable_limit: u16,
    close: C,
}

impl<C: FnMut(Socket)> Shard<C> {
    /// A reservation counts against its mode's quota but stays invisible to /join.
    pub fn new(reusable_limit: u16, close: C) -> Self {
        Self {
            slots: BTreeMap::new(),
            reusable_limit,
            close,
        }
    }

    pub fn reap(&mut self, now: Duration) {
        self.slots.retain(|_, record| {
            if now >= record.expires {
                record.attempts.close_all(&mut self.close);
                return false;
            }
            record.attempts.reap(now, &mut self.close);
            true
        });
    }

    fn reserve(
        &mut self,
        now: Duration,
        sender: &Sender,
        mode: Mode,
        issue: impl FnOnce() -> (Slot, Token),
    ) -> Reply {
        self.reap(now);
        if mode == Mode::Reusable
            && self.slots.values().filter(|r| r.reusable()).count()
                >= usize::from(self.reusable_limit)
        {
            return Reply::Rejected(Rejection::Full);
        }
        // Always starting at zero or at the previous slot makes recent
        // registrations predictable. Probe at most once around the shard.
        let (start, token) = issue();
        let Some(slot) = (0..SLOT_COUNT)
            .map(|n| Slot((start.index() + n) % SLOT_COUNT))
            .find(|s| !self.slots.contains_key(s))
        else {
            return Reply::Rejected(Rejection::Full);
        };
        let lease = Lease { slot, token };
        self.slots.insert(
            slot,
            Record {
                lease,
                principal: sender.principal,
                expires: now.saturating_add(RESERVATION),
                binding: Binding::Reserved(sender.socket, mode),
                attempts: Attempts::default(),
            },
        );
        Reply::Reserved(lease)
    }

    /// The host supplies a fresh random search origin and an independent
    /// random bearer token per registration. Neither comes from the sender.
    ///
    /// # Errors
    /// A replayed request number is a socket protocol violation. A lost lease
    /// is scoped to the request, so other offers on that socket can continue.
    pub fn control(
        &mut self,
        now: Duration,
        sender: &mut Sender,
        request: NonZeroU32,
        control: Control,
        issue: impl FnOnce() -> (Slot, Token),
    ) -> Result<Reply, OutOfOrder> {
        if request.get() <= sender.latest {
            return Err(OutOfOrder);
        }
        sender.latest = request.get();
        let lease = match control {
            Control::Register(mode) => return Ok(self.reserve(now, sender, mode, issue)),
            Control::Activate(lease)
            | Control::Renew(lease)
            | Control::Resume(lease, _)
            | Control::Release(lease) => lease,
        };
        let lost = Reply::Rejected(Rejection::LeaseLost);
        let Some(record) = self
            .slots
            .get_mut(&lease.slot)
            .filter(|r| r.lease == lease && r.principal == sender.principal && now < r.expires)
        else {
            return Ok(lost);
        };
        let socket = sender.socket;
        match control {
            Control::Activate(_) if record.owner() == Some(socket) => {
                let Binding::Reserved(_, mode) = record.binding else {
                    return Ok(lost);
                };
                record.binding = Binding::Active {
                    sender: Some(socket),
                    epoch: 0,
                    lifetime: Lifetime::activate(mode, now),
                };
            }
            Control::Renew(_) if record.active() == Some(socket) => {}
            Control::Release(_) if record.owner() == Some(socket) => {
                record.attempts.close_all(&mut self.close);
                self.slots.remove(&lease.slot);
                return Ok(Reply::Released);
            }
            Control::Resume(_, next) => {
                let Binding::Active { sender, epoch, .. } = &mut record.binding else {
                    return Ok(lost);
                };
                if next.get() <= *epoch || *sender == Some(socket) {
                    return Ok(lost);
                }
                record.attempts.suspend(&mut self.close);
                *sender = Some(socket);
                *epoch = next.get();
            }
            _ => return Ok(lost),
        }
        Ok(record.extend(now))
    }

    #[expect(
        clippy::needless_pass_by_value,
        reason = "consume the socket to fence late callbacks"
    )]
    pub fn disconnect_sender(&mut self, sender: Sender) {
        self.slots.retain(|_, record| {
            if record.owner() != Some(sender.socket) {
                return true;
            }
            let Binding::Active { sender, .. } = &mut record.binding else {
                return false;
            };
            *sender = None;
            record.attempts.suspend(&mut self.close);
            true
        });
    }

    /// # Errors
    /// A socket may bind only once. Unknown routes and inactive slots share
    /// the same failure, including after reallocation to another lease.
    pub fn receive<'a>(
        &mut self,
        now: Duration,
        receiver: &mut Receiver,
        command: JoinCommand<'a>,
        issue: impl FnOnce() -> AttemptId,
    ) -> Result<Forward<'a>, Refusal> {
        let slot = match command {
            JoinCommand::Join(slot, _) | JoinCommand::Rejoin(slot, _)
                if receiver.route.is_none() =>
            {
                slot
            }
            JoinCommand::Join(..) | JoinCommand::Rejoin(..) => return Err(Refusal::Unavailable),
            _ => receiver.route.ok_or(Refusal::Unavailable)?.lease.slot,
        };
        let record = self
            .slots
            .get_mut(&slot)
            .filter(|r| now < r.expires)
            .ok_or(Refusal::Unavailable)?;
        let sender = record.active().ok_or(Refusal::Unavailable)?;
        if receiver
            .route
            .is_some_and(|route| route.lease != record.lease)
        {
            return Err(Refusal::Unavailable);
        }
        record.attempts.reap(now, &mut self.close);
        let (attempt, event) = record.attempts.receive(now, receiver, command, issue)?;
        let route = Route {
            lease: record.lease,
            attempt,
        };
        receiver.route = Some(route);
        Ok(Forward {
            sender,
            route,
            event,
        })
    }

    /// # Errors
    /// Stale replies and invalid transitions are never forwarded or applied
    /// to another attempt, even if both use the same sender socket.
    pub fn respond<'a>(
        &mut self,
        now: Duration,
        sender: &Sender,
        route: Route,
        response: Response<'a>,
    ) -> Result<Outcome<'a>, OutOfOrder> {
        let record = self
            .slots
            .get_mut(&route.lease.slot)
            .filter(|r| {
                r.lease == route.lease && now < r.expires && r.active() == Some(sender.socket)
            })
            .ok_or(OutOfOrder)?;
        record.attempts.reap(now, &mut self.close);
        record
            .attempts
            .respond(route.attempt, response, &mut self.close)
    }

    #[expect(
        clippy::needless_pass_by_value,
        reason = "a disconnected receiver cannot send another frame"
    )]
    pub fn disconnect_receiver(
        &mut self,
        now: Duration,
        receiver: Receiver,
    ) -> Option<Forward<'static>> {
        let route = receiver.route?;
        let record = self
            .slots
            .get_mut(&route.lease.slot)
            .filter(|r| r.lease == route.lease && now < r.expires)?;
        let sender = record.active()?;
        record
            .attempts
            .depart(route.attempt, receiver.socket)
            .then_some(Forward {
                sender,
                route,
                event: SenderEvent::Departed,
            })
    }
}

#[cfg(test)]
#[path = "routing_tests.rs"]
mod tests;
