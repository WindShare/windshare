use super::{
    AttemptId, Duration, Error, JoinCommand, JoinEvent, Outcome, Receiver, Refusal, Response,
    SenderEvent, Socket, SourceBucket,
};
use crate::rate::Interruptions;
use alloc::vec::Vec;

const MAX_ATTEMPTS: usize = 2;
const HANDSHAKE: Duration = Duration::from_secs(15);
// Only the sender knows the instant of commitment. Allow for all remaining
// handshake work plus its receipt window, without extending on reconnect.
const RECEIPT: Duration = Duration::from_secs(30);

#[derive(Clone, Copy, Eq, PartialEq)]
#[cfg_attr(
    any(test, feature = "hibernation"),
    derive(serde::Deserialize, serde::Serialize)
)]
enum Phase {
    Incoming,
    Answered,
    Submitted,
    Delivered,
    ReceiptSent,
    RequestingProof,
    ProofSent,
    Recovering,
}

#[cfg_attr(
    any(test, feature = "hibernation"),
    derive(serde::Deserialize, serde::Serialize)
)]
struct Attempt {
    id: AttemptId,
    source: SourceBucket,
    peer: Option<Socket>,
    deadline: Duration,
    phase: Phase,
}

impl Attempt {
    fn submitted(&self) -> bool {
        !matches!(self.phase, Phase::Incoming | Phase::Answered)
    }

    fn detach(&mut self, close: &mut Vec<Socket>) {
        if let Some(socket) = self.peer.take() {
            close.push(socket);
        }
    }
}

#[derive(Default)]
#[cfg_attr(
    any(test, feature = "hibernation"),
    derive(serde::Deserialize, serde::Serialize)
)]
pub(super) struct Attempts {
    active: Vec<Attempt>,
    interruptions: Interruptions,
}

pub(super) enum Departure {
    CancelHandshake,
    AwaitRecovery,
}

impl Attempts {
    pub(super) fn deadline(&self) -> Option<Duration> {
        self.active.iter().map(|attempt| attempt.deadline).min()
    }

    #[cfg(any(test, feature = "hibernation"))]
    pub(super) fn expire_history(&mut self, now: Duration) {
        self.interruptions.expire(now);
    }

    #[cfg(any(test, feature = "hibernation"))]
    pub(super) fn is_empty(&self) -> bool {
        self.active.is_empty() && self.interruptions.is_empty()
    }

    #[cfg(any(test, feature = "hibernation"))]
    pub(super) fn valid(&self, now: Duration, attached: bool) -> bool {
        self.active.len() <= MAX_ATTEMPTS
            && self.interruptions.valid(now)
            && self.active.iter().enumerate().all(|(index, a)| {
                let window = if a.submitted() {
                    HANDSHAKE + RECEIPT
                } else {
                    HANDSHAKE
                };
                a.deadline <= now.saturating_add(window)
                    && (a.submitted() || a.peer.is_some())
                    && (attached || a.peer.is_none())
                    && !self.active[..index].iter().any(|other| other.id == a.id)
            })
    }

    #[cfg(any(test, feature = "hibernation"))]
    pub(super) fn receivers(&self) -> impl Iterator<Item = (Socket, AttemptId)> + '_ {
        self.active.iter().filter_map(|a| Some((a.peer?, a.id)))
    }

    pub(super) fn close_all(&mut self, close: &mut Vec<Socket>) {
        for mut attempt in self.active.drain(..) {
            attempt.detach(close);
        }
    }

    pub(super) fn reap(&mut self, now: Duration, close: &mut Vec<Socket>) -> bool {
        let before = self.active.len();
        self.active.retain_mut(|a| {
            if now < a.deadline {
                return true;
            }
            if a.phase == Phase::Answered {
                self.interruptions.record(a.deadline, a.source);
            }
            a.detach(close);
            false
        });
        before != self.active.len()
    }

    pub(super) fn suspend(&mut self, close: &mut Vec<Socket>) {
        self.active.retain_mut(|a| {
            a.detach(close);
            a.submitted()
        });
    }

    pub(super) fn depart(
        &mut self,
        now: Duration,
        id: AttemptId,
        socket: Socket,
    ) -> Option<Departure> {
        let i = self
            .active
            .iter()
            .position(|a| a.id == id && a.peer == Some(socket))?;
        // After WSP3, a queued sender commit may still win. Never translate
        // receiver disconnect into cancellation of that delivery.
        if self.active[i].submitted() {
            self.active[i].peer = None;
            return Some(Departure::AwaitRecovery);
        }
        let attempt = self.active.swap_remove(i);
        if attempt.phase == Phase::Answered {
            self.interruptions
                .record(now.min(attempt.deadline), attempt.source);
        }
        Some(Departure::CancelHandshake)
    }

    pub(super) fn receive<'a>(
        &mut self,
        now: Duration,
        receiver: &Receiver,
        command: JoinCommand<'a>,
        issue: impl FnOnce() -> AttemptId,
        available: impl FnOnce() -> bool,
    ) -> Result<(AttemptId, SenderEvent<'a>), Refusal> {
        let peer = Some(receiver.socket);
        match command {
            JoinCommand::Join(_, point) => {
                if self.interruptions.cooling(now, receiver.source) {
                    return Err(Refusal::RateLimited);
                }
                if self.active.len() >= MAX_ATTEMPTS || !available() {
                    return Err(Refusal::Busy);
                }
                let id = issue();
                if self.active.iter().any(|a| a.id == id) {
                    return Err(Refusal::Busy);
                }
                self.active.push(Attempt {
                    id,
                    source: receiver.source,
                    peer,
                    deadline: now.saturating_add(HANDSHAKE),
                    phase: Phase::Incoming,
                });
                Ok((id, SenderEvent::Incoming(point)))
            }
            JoinCommand::Rejoin(_, id) => {
                let a = self
                    .active
                    .iter_mut()
                    .find(|a| a.id == id && a.submitted())
                    .ok_or(Refusal::Unavailable)?;
                if a.peer.is_some() || !available() {
                    return Err(Refusal::Busy);
                }
                a.peer = peer;
                a.phase = Phase::RequestingProof;
                Ok((id, SenderEvent::Reconnecting))
            }
            _ => {
                let id = receiver.route.ok_or(Refusal::Unavailable)?.attempt;
                let a = self
                    .active
                    .iter_mut()
                    .find(|a| a.id == id && a.peer == peer)
                    .ok_or(Refusal::Unavailable)?;
                let (next, event) = match (a.phase, command) {
                    (Phase::Answered, JoinCommand::Prove(tag)) => {
                        (Phase::Submitted, SenderEvent::Proof(tag))
                    }
                    (Phase::ProofSent, JoinCommand::Recover(request)) => {
                        (Phase::Recovering, SenderEvent::Request(request))
                    }
                    (Phase::Delivered | Phase::ProofSent, JoinCommand::Acknowledge(tag)) => {
                        (Phase::ReceiptSent, SenderEvent::Receipt(tag))
                    }
                    _ => return Err(Refusal::Unavailable),
                };
                if !available() {
                    return Err(Refusal::Busy);
                }
                if next == Phase::Submitted {
                    a.deadline = a.deadline.saturating_add(RECEIPT);
                }
                a.phase = next;
                Ok((id, event))
            }
        }
    }

    pub(super) fn respond<'a>(
        &mut self,
        now: Duration,
        id: AttemptId,
        response: Response<'a>,
        close: &mut Vec<Socket>,
        available: impl FnOnce(Socket) -> bool,
    ) -> Result<Outcome<'a>, Error> {
        let i = self
            .active
            .iter()
            .position(|a| a.id == id)
            .ok_or(Error::OutOfOrder)?;
        let a = &mut self.active[i];
        match response {
            Response::Refuse(reason) => {
                if let Some(peer) = a.peer
                    && !available(peer)
                {
                    return Err(Error::Backpressure(peer));
                }
                // A submitted exchange that ends before delivery is observable.
                // Busy senders, lost acknowledgements and recovery are exempt.
                if a.phase == Phase::Submitted && reason == Refusal::Unavailable {
                    self.interruptions.record(now, a.source);
                }
                let peer = self.active.swap_remove(i).peer;
                return Ok(peer.map_or(Outcome::Finished, |socket| {
                    Outcome::Send(socket, JoinEvent::Refused(reason))
                }));
            }
            Response::Finish if a.phase == Phase::ReceiptSent => {
                self.active.swap_remove(i).detach(close);
                return Ok(Outcome::Finished);
            }
            _ => {}
        }
        let peer = a.peer.ok_or(Error::OutOfOrder)?;
        let (next, event) = match (a.phase, response) {
            (Phase::Incoming, Response::Answer(point)) => {
                (Phase::Answered, JoinEvent::Answered(id, point))
            }
            (Phase::Submitted | Phase::Recovering, Response::Deliver(body)) => {
                (Phase::Delivered, JoinEvent::Delivered(body))
            }
            (Phase::RequestingProof, Response::SupplyProof(tag)) => {
                (Phase::ProofSent, JoinEvent::RecoveryProof(tag))
            }
            _ => return Err(Error::OutOfOrder),
        };
        if !available(peer) {
            return Err(Error::Backpressure(peer));
        }
        a.phase = next;
        Ok(Outcome::Send(peer, event))
    }
}
