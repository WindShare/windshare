use super::*;
use crate::{Delivery, Recovery};
use alloc::vec::Vec;
use core::cell::RefCell;

const START: Duration = Duration::ZERO;
const OWNER: Owner = Owner::Device([1; 16]);
const LIVE: Reply = Reply::Live {
    ttl_seconds: TTL_SECONDS,
};
const LOST: Reply = Reply::Rejected(Rejection::LeaseLost);
const POINT: &[u8; 32] = &[1; 32];
const TAG: &[u8; 32] = &[2; 32];
const PAYLOAD: Delivery = Delivery(&[3; 80]);
const REQUEST: Recovery = Recovery(&[4; 36]);

fn quotas() -> Quotas {
    Quotas {
        reusable: 1,
        ..Quotas::default()
    }
}

fn sender(id: u64) -> Sender {
    Sender::new(Socket(id), OWNER)
}
fn receiver(id: u64) -> Receiver {
    Receiver::new(Socket(id), SourceBucket::V4(core::net::Ipv4Addr::LOCALHOST))
}
fn number(n: u32) -> NonZeroU32 {
    NonZeroU32::new(n).unwrap()
}

fn apply<C: FnMut(Socket)>(
    shard: &mut Shard<C>,
    s: &mut Sender,
    now: Duration,
    c: Control,
) -> Reply {
    let id = s.latest + 1;
    let token = Token::new([u8::try_from(id % 255 + 1).unwrap(); 32]).unwrap();
    let start = Slot(u16::try_from(id % u32::from(SLOT_COUNT)).unwrap());
    shard
        .control(now, s, number(id), Ok(c), || (start, token))
        .unwrap()
}

fn reserve<C: FnMut(Socket)>(shard: &mut Shard<C>, s: &mut Sender, mode: Mode) -> Lease {
    let Reply::Reserved(lease) = apply(shard, s, START, Control::Register(mode)) else {
        panic!("reserve failed")
    };
    lease
}

fn activate<C: FnMut(Socket)>(shard: &mut Shard<C>, s: &mut Sender) -> Lease {
    let lease = reserve(shard, s, Mode::Single);
    assert_eq!(apply(shard, s, START, Control::Activate(lease)), LIVE);
    lease
}

fn join<C: FnMut(Socket)>(
    shard: &mut Shard<C>,
    r: &mut Receiver,
    lease: Lease,
    id: u8,
) -> Result<Route, Refusal> {
    let attempt = AttemptId::new([id; 16]).unwrap();
    let f = shard.receive(
        START,
        r,
        JoinCommand::Join(lease.slot, POINT),
        || attempt,
        |_| true,
    )?;
    assert_eq!(f.route, Route { lease, attempt });
    assert!(f.event == SenderEvent::Incoming(POINT));
    Ok(f.route)
}

fn submit<C: FnMut(Socket)>(shard: &mut Shard<C>, s: &Sender, r: &mut Receiver, route: Route) {
    let answer = shard.respond(START, s, route, Response::Answer(POINT), |_| true);
    assert!(
        matches!(answer, Ok(Outcome::Send(peer, JoinEvent::Answered(id, _)))
        if peer == r.socket && id == route.attempt)
    );
    let f = shard
        .receive(
            START,
            r,
            JoinCommand::Prove(TAG),
            || unreachable!(),
            |_| true,
        )
        .unwrap();
    assert!(f.sender == s.socket && f.route == route && f.event == SenderEvent::Proof(TAG));
}

#[test]
fn reserved_slots_are_invisible_and_replays_cannot_extend_them() {
    let mut shard = Shard::new(quotas(), |_| {});
    let mut s = sender(1);
    let lease = reserve(&mut shard, &mut s, Mode::Reusable);
    assert_eq!(
        join(&mut shard, &mut receiver(10), lease, 1),
        Err(Refusal::Unavailable)
    );
    assert_eq!(
        shard.control(
            START,
            &mut s,
            number(1),
            Ok(Control::Register(Mode::Reusable)),
            || unreachable!()
        ),
        Err(Error::OutOfOrder)
    );
    assert_eq!(
        apply(&mut shard, &mut s, START, Control::Register(Mode::Reusable)),
        Reply::Rejected(Rejection::Full)
    );
    assert_eq!(
        apply(&mut shard, &mut s, START, Control::Renew(lease)),
        LOST
    );
    assert_eq!(
        apply(&mut shard, &mut s, START, Control::Resume(lease, number(1))),
        LOST
    );
    let other = reserve(&mut shard, &mut s, Mode::Single);
    assert_eq!(
        apply(&mut shard, &mut s, START, Control::Release(other)),
        Reply::Released
    );
    assert_eq!(
        apply(&mut shard, &mut s, RESERVATION, Control::Activate(lease)),
        LOST
    );
    shard.reap(RESERVATION);
    assert!(shard.slots.is_empty());
}

#[test]
fn renewal_and_resume_cannot_turn_a_single_pickup_into_a_reusable_one() {
    let mut shard = Shard::new(quotas(), |_| {});
    let mut s = sender(1);
    let mut next = sender(2);
    let single = reserve(&mut shard, &mut s, Mode::Single);
    let reusable = reserve(&mut shard, &mut s, Mode::Reusable);
    let active = Duration::from_secs(10);
    for lease in [single, reusable] {
        assert_eq!(
            apply(&mut shard, &mut s, active, Control::Activate(lease)),
            LIVE
        );
    }
    for seconds in [40, 80] {
        let now = active.saturating_add(Duration::from_secs(seconds));
        assert_eq!(
            apply(&mut shard, &mut s, now, Control::Renew(reusable)),
            LIVE
        );
        let Reply::Live { ttl_seconds } = apply(&mut shard, &mut s, now, Control::Renew(single))
        else {
            panic!("expired too early")
        };
        assert_eq!(u64::from(ttl_seconds.get()), 45.min(120 - seconds));
    }
    let deadline = active.saturating_add(SINGLE_WINDOW);
    let last = deadline.checked_sub(Duration::from_millis(10)).unwrap();
    assert_eq!(
        apply(
            &mut shard,
            &mut next,
            last,
            Control::Resume(single, number(1))
        ),
        Reply::Live {
            ttl_seconds: NonZeroU16::MIN
        }
    );
    assert_eq!(
        apply(&mut shard, &mut next, deadline, Control::Renew(single)),
        LOST
    );
    assert_eq!(
        apply(
            &mut shard,
            &mut s,
            deadline,
            Control::Resume(single, number(2))
        ),
        LOST
    );
    assert_eq!(
        apply(&mut shard, &mut s, deadline, Control::Renew(reusable)),
        LIVE
    );
}

#[test]
fn full_shard_reuses_only_free_slots_and_fences_previous_owner() {
    let mut shard = Shard::new(
        Quotas {
            reusable: 0,
            per_device: SLOT_COUNT,
            ..Quotas::default()
        },
        |_| {},
    );
    let mut s = sender(1);
    let first = activate(&mut shard, &mut s);
    for _ in 1..SLOT_COUNT {
        reserve(&mut shard, &mut s, Mode::Single);
    }
    assert_eq!(
        apply(&mut shard, &mut s, START, Control::Register(Mode::Single)),
        Reply::Rejected(Rejection::Full)
    );
    assert_eq!(
        apply(&mut shard, &mut s, START, Control::Release(first)),
        Reply::Released
    );
    let next = activate(&mut shard, &mut s);
    assert_eq!(first.slot, next.slot);
    assert_ne!(first.token, next.token);
    for control in [
        Control::Renew(first),
        Control::Release(first),
        Control::Resume(first, number(1)),
    ] {
        assert_eq!(apply(&mut shard, &mut s, START, control), LOST);
    }
    assert_eq!(apply(&mut shard, &mut s, START, Control::Renew(next)), LIVE);
}

#[test]
fn resume_fences_old_sockets_and_preserves_independent_leases() {
    let mut shard = Shard::new(quotas(), |_| {});
    let mut old = sender(1);
    let mut fresh = sender(2);
    let a = activate(&mut shard, &mut old);
    let b = activate(&mut shard, &mut old);
    let mut stranger = Sender::new(Socket(3), Owner::Device([2; 16]));
    let resume = Control::Resume(a, number(2));
    assert_eq!(apply(&mut shard, &mut stranger, START, resume), LOST);
    assert_eq!(
        apply(&mut shard, &mut fresh, START, Control::Renew(a)),
        LOST
    );
    assert_eq!(apply(&mut shard, &mut fresh, START, resume), LIVE);
    for control in [
        Control::Resume(a, number(1)),
        resume,
        Control::Release(a),
        Control::Renew(a),
    ] {
        assert_eq!(apply(&mut shard, &mut old, START, control), LOST);
    }
    assert_eq!(apply(&mut shard, &mut old, START, Control::Renew(b)), LIVE);
    shard.disconnect_sender(old);
    assert_eq!(
        join(&mut shard, &mut receiver(11), b, 1),
        Err(Refusal::Unavailable)
    );
    assert_eq!(
        apply(&mut shard, &mut fresh, START, Control::Activate(a)),
        LOST
    );
    assert_eq!(
        apply(
            &mut shard,
            &mut fresh,
            TTL.checked_sub(Duration::from_secs(1)).unwrap(),
            Control::Renew(a)
        ),
        LIVE
    );
    assert_eq!(
        apply(&mut shard, &mut fresh, TTL, Control::Resume(b, number(1))),
        LOST
    );
    assert_eq!(
        apply(&mut shard, &mut fresh, TTL, Control::Release(a)),
        Reply::Released
    );
}

#[test]
fn only_the_committed_attempt_can_request_recovery() {
    let closed = RefCell::new(Vec::new());
    let mut shard = Shard::new(quotas(), |socket| closed.borrow_mut().push(socket));
    let mut old = sender(1);
    let lease = activate(&mut shard, &mut old);
    let mut r = receiver(10);
    let route = join(&mut shard, &mut r, lease, 1).unwrap();
    let mut other = receiver(11);
    let early = join(&mut shard, &mut other, lease, 2).unwrap();
    assert_eq!(
        join(&mut shard, &mut receiver(12), lease, 3),
        Err(Refusal::Busy)
    );
    assert!(
        shard
            .respond(START, &old, route, Response::Deliver(PAYLOAD), |_| true)
            .is_err()
    );
    submit(&mut shard, &old, &mut r, route);
    assert!(
        shard
            .receive(
                START,
                &mut r,
                JoinCommand::Prove(TAG),
                || unreachable!(),
                |_| true
            )
            .is_err()
    );
    assert!(
        shard
            .respond(START, &old, route, Response::Answer(POINT), |_| true)
            .is_err()
    );
    let mut new = sender(2);
    assert_eq!(
        apply(
            &mut shard,
            &mut new,
            START,
            Control::Resume(lease, number(1))
        ),
        LIVE
    );
    assert_eq!(*closed.borrow(), [Socket(10), Socket(11)]);
    assert!(
        shard
            .respond(START, &old, route, Response::Deliver(PAYLOAD), |_| true)
            .is_err()
    );
    let mut peer = receiver(12);
    let rejoin = |id| JoinCommand::Rejoin(lease.slot, id);
    assert!(
        shard
            .receive(
                START,
                &mut peer,
                rejoin(early.attempt),
                || unreachable!(),
                |_| true
            )
            .is_err()
    );
    let f = shard
        .receive(
            START,
            &mut peer,
            rejoin(route.attempt),
            || unreachable!(),
            |_| true,
        )
        .unwrap();
    assert!(f.route == route && f.sender == new.socket && f.event == SenderEvent::Reconnecting);
    assert!(shard.disconnect_receiver(START, r).is_none());
    assert!(
        shard
            .respond(START, &new, route, Response::Deliver(PAYLOAD), |_| true)
            .is_err()
    );
    assert!(matches!(
        shard.respond(START, &new, route, Response::SupplyProof(TAG), |_| true),
        Ok(Outcome::Send(Socket(12), JoinEvent::RecoveryProof(_)))
    ));
    assert!(
        shard
            .respond(START, &new, route, Response::Deliver(PAYLOAD), |_| true)
            .is_err()
    );
    let request = shard
        .receive(
            START,
            &mut peer,
            JoinCommand::Recover(REQUEST),
            || unreachable!(),
            |_| true,
        )
        .unwrap();
    assert!(request.event == SenderEvent::Request(REQUEST));
    assert!(
        shard
            .receive(
                START,
                &mut peer,
                JoinCommand::Recover(REQUEST),
                || unreachable!(),
                |_| true
            )
            .is_err()
    );
    assert!(matches!(
        shard.respond(START, &new, route, Response::Deliver(PAYLOAD), |_| true),
        Ok(Outcome::Send(Socket(12), JoinEvent::Delivered(_)))
    ));
    assert!(
        shard
            .respond(START, &new, route, Response::Finish, |_| true)
            .is_err()
    );
    let ack = shard
        .receive(
            START,
            &mut peer,
            JoinCommand::Acknowledge(TAG),
            || unreachable!(),
            |_| true,
        )
        .unwrap();
    assert!(ack.event == SenderEvent::Receipt(TAG));
    assert!(matches!(
        shard.respond(START, &new, route, Response::Finish, |_| true),
        Ok(Outcome::Finished)
    ));
    assert!(
        shard
            .respond(START, &new, route, Response::Finish, |_| true)
            .is_err()
    );
    assert_eq!(closed.borrow().last(), Some(&Socket(12)));
}

#[test]
fn disconnect_before_proof_cancels_once_and_receipt_loss_never_restarts_authentication() {
    let mut shard = Shard::new(quotas(), |_| {});
    let mut s = sender(1);
    let lease = activate(&mut shard, &mut s);
    let mut r = receiver(10);
    let early = join(&mut shard, &mut r, lease, 1).unwrap();
    assert!(join(&mut shard, &mut r, lease, 2).is_err());
    let gone = shard.disconnect_receiver(START, r).unwrap();
    assert!(gone.route == early && gone.event == SenderEvent::Departed);
    assert!(
        shard
            .respond(START, &s, early, Response::Answer(POINT), |_| true)
            .is_err()
    );
    let mut r = receiver(11);
    let route = join(&mut shard, &mut r, lease, 2).unwrap();
    submit(&mut shard, &s, &mut r, route);
    assert!(matches!(
        shard.respond(START, &s, route, Response::Deliver(PAYLOAD), |_| true),
        Ok(Outcome::Send(_, JoinEvent::Delivered(_)))
    ));
    assert!(shard.disconnect_receiver(START, r).is_none());
    let mut retry = receiver(12);
    let rejoin = JoinCommand::Rejoin(lease.slot, route.attempt);
    assert!(
        shard
            .receive(START, &mut retry, rejoin, || unreachable!(), |_| true)
            .is_ok()
    );
    assert!(
        shard
            .receive(
                START,
                &mut receiver(13),
                rejoin,
                || unreachable!(),
                |_| true
            )
            .is_err()
    );
    assert!(matches!(
        shard.respond(START, &s, route, Response::SupplyProof(TAG), |_| true),
        Ok(Outcome::Send(_, JoinEvent::RecoveryProof(_)))
    ));
    assert!(
        shard
            .receive(
                START,
                &mut retry,
                JoinCommand::Acknowledge(TAG),
                || unreachable!(),
                |_| true
            )
            .is_ok()
    );
    assert!(shard.disconnect_receiver(START, retry).is_none());
    assert!(matches!(
        shard.respond(START, &s, route, Response::Finish, |_| true),
        Ok(Outcome::Finished)
    ));
}

#[test]
fn timeouts_and_refusals_free_capacity_without_a_timer() {
    let closed = RefCell::new(Vec::new());
    let mut shard = Shard::new(quotas(), |socket| closed.borrow_mut().push(socket));
    let mut s = sender(1);
    let lease = activate(&mut shard, &mut s);
    let a = join(&mut shard, &mut receiver(10), lease, 1).unwrap();
    let b = join(&mut shard, &mut receiver(11), lease, 2).unwrap();
    assert!(matches!(
        shard.respond(START, &s, a, Response::Refuse(Refusal::Busy), |_| true),
        Ok(Outcome::Send(Socket(10), JoinEvent::Refused(Refusal::Busy)))
    ));
    assert!(
        shard
            .respond(
                Duration::from_secs(15),
                &s,
                b,
                Response::Answer(POINT),
                |_| true
            )
            .is_err()
    );
    assert_eq!(*closed.borrow(), [Socket(11)]);
    assert!(
        shard
            .receive(
                TTL,
                &mut receiver(12),
                JoinCommand::Join(lease.slot, POINT),
                || unreachable!(),
                |_| true
            )
            .is_err()
    );
    shard.reap(TTL);
    assert!(shard.slots.is_empty());
}
