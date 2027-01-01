use super::{
    AttemptId, Duration, JoinCommand, JoinEvent, OutOfOrder, Outcome, Receiver, Refusal, Response,
    SenderEvent, Socket,
};
use alloc::vec::Vec;

const MAX_ATTEMPTS: usize = 2;
const HANDSHAKE: Duration = Duration::from_secs(15);
// Only the sender knows the instant of commitment. Allow for all remaining
// handshake work plus its receipt window, without extending on reconnect.
const RECEIPT: Duration = Duration::from_secs(30);

#[derive(Clone, Copy, Eq, PartialEq)]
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

struct Attempt {
    id: AttemptId,
    peer: Option<Socket>,
    deadline: Duration,
    phase: Phase,
}

impl Attempt {
    fn submitted(&self) -> bool {
        !matches!(self.phase, Phase::Incoming | Phase::Answered)
    }

    fn detach(&mut self, close: &mut impl FnMut(Socket)) {
        if let Some(socket) = self.peer.take() {
            close(socket);
        }
    }
}

#[derive(Default)]
pub(super) struct Attempts(Vec<Attempt>);

impl Attempts {
    pub(super) fn close_all(&mut self, close: &mut impl FnMut(Socket)) {
        for mut attempt in self.0.drain(..) {
            attempt.detach(close);
        }
    }

    pub(super) fn reap(&mut self, now: Duration, close: &mut impl FnMut(Socket)) {
        self.0.retain_mut(|a| {
            if now < a.deadline {
                return true;
            }
            a.detach(close);
            false
        });
    }

    pub(super) fn suspend(&mut self, close: &mut impl FnMut(Socket)) {
        self.0.retain_mut(|a| {
            a.detach(close);
            a.submitted()
        });
    }

    pub(super) fn depart(&mut self, id: AttemptId, socket: Socket) -> bool {
        let Some(i) = self
            .0
            .iter()
            .position(|a| a.id == id && a.peer == Some(socket))
        else {
            return false;
        };
        // After WSP3, a queued sender commit may still win. Never translate
        // receiver disconnect into cancellation of that delivery.
        if self.0[i].submitted() {
            self.0[i].peer = None;
            return false;
        }
        self.0.swap_remove(i);
        true
    }

    pub(super) fn receive<'a>(
        &mut self,
        now: Duration,
        receiver: &Receiver,
        command: JoinCommand<'a>,
        issue: impl FnOnce() -> AttemptId,
    ) -> Result<(AttemptId, SenderEvent<'a>), Refusal> {
        let peer = Some(receiver.socket);
        match command {
            JoinCommand::Join(_, point) => {
                if self.0.len() >= MAX_ATTEMPTS {
                    return Err(Refusal::Busy);
                }
                let id = issue();
                if self.0.iter().any(|a| a.id == id) {
                    return Err(Refusal::Busy);
                }
                self.0.push(Attempt {
                    id,
                    peer,
                    deadline: now.saturating_add(HANDSHAKE),
                    phase: Phase::Incoming,
                });
                Ok((id, SenderEvent::Incoming(point)))
            }
            JoinCommand::Rejoin(_, id) => {
                let a = self
                    .0
                    .iter_mut()
                    .find(|a| a.id == id && a.submitted())
                    .ok_or(Refusal::Unavailable)?;
                if a.peer.is_some() {
                    return Err(Refusal::Busy);
                }
                a.peer = peer;
                a.phase = Phase::RequestingProof;
                Ok((id, SenderEvent::Reconnecting))
            }
            _ => {
                let id = receiver.route.ok_or(Refusal::Unavailable)?.attempt;
                let a = self
                    .0
                    .iter_mut()
                    .find(|a| a.id == id && a.peer == peer)
                    .ok_or(Refusal::Unavailable)?;
                let (next, event) = match (a.phase, command) {
                    (Phase::Answered, JoinCommand::Prove(tag)) => {
                        a.deadline = a.deadline.saturating_add(RECEIPT);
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
                a.phase = next;
                Ok((id, event))
            }
        }
    }

    pub(super) fn respond<'a>(
        &mut self,
        id: AttemptId,
        response: Response<'a>,
        close: &mut impl FnMut(Socket),
    ) -> Result<Outcome<'a>, OutOfOrder> {
        let i = self.0.iter().position(|a| a.id == id).ok_or(OutOfOrder)?;
        let a = &mut self.0[i];
        match response {
            Response::Refuse(reason) => {
                let peer = self.0.swap_remove(i).peer;
                return Ok(peer.map_or(Outcome::Finished, |socket| {
                    Outcome::Send(socket, JoinEvent::Refused(reason))
                }));
            }
            Response::Finish if a.phase == Phase::ReceiptSent => {
                self.0.swap_remove(i).detach(close);
                return Ok(Outcome::Finished);
            }
            _ => {}
        }
        let peer = a.peer.ok_or(OutOfOrder)?;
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
            _ => return Err(OutOfOrder),
        };
        a.phase = next;
        Ok(Outcome::Send(peer, event))
    }
}
