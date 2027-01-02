use super::*;
#[path = "hibernation_tests.rs"]
mod hibernation;
use crate::{
    Anonymous, Control, Delivery, Lease, Mode, Refusal, Rejection, Reply, Route, SenderEvent,
};
use alloc::vec::Vec;
use core::{
    net::Ipv4Addr,
    num::{NonZeroU16, NonZeroU32},
};

type Node = Service;
const HOME: SourceBucket = SourceBucket::V4(Ipv4Addr::new(192, 0, 2, 1));
const SHOP: SourceBucket = SourceBucket::V4(Ipv4Addr::new(192, 0, 2, 2));
const START: Duration = Duration::ZERO;
const SENDER: Socket = Socket(1);
const RECEIVER: Socket = Socket(10);
const SINGLE: Control = Control::Register(Mode::Single);
const REUSABLE: Control = Control::Register(Mode::Reusable);
const THROTTLED: Reply = Reply::Rejected(Rejection::Throttled);
const FORBIDDEN: Reply = Reply::Rejected(Rejection::Forbidden);
const LIVE: Reply = Reply::Live {
    ttl_seconds: NonZeroU16::new(45).unwrap(),
};
const POINT: &[u8; 32] = &[1; 32];
const TAG: &[u8; 32] = &[2; 32];

fn seconds(value: u64) -> Duration {
    Duration::from_secs(value)
}

fn account(id: u8) -> Grant {
    Grant::Account {
        generation: 1,
        issuer: [9; 32],
        account: [id; 16],
        valid_until: seconds(3600),
    }
}

fn quotas() -> Quotas {
    Quotas {
        anonymous_per_source: 1,
        per_account: 1,
        per_device: 1,
        reusable: 2,
    }
}

fn node(policy: Policy) -> Node {
    Service::new(policy, quotas())
}

fn opened(grant: Grant) -> Node {
    let mut node = node(Policy::Official);
    node.open_sender(START, SENDER, HOME, grant).unwrap();
    node
}

fn fixture_lease(id: u8) -> Lease {
    Lease {
        slot: Slot::new(u16::from(id)).unwrap(),
        token: Token::new([id; 32]).unwrap(),
    }
}

fn number(id: u32) -> NonZeroU32 {
    NonZeroU32::new(id).unwrap()
}

fn written(node: &mut Node, frame: Frame, target: Socket, expected: &[u8]) {
    assert_eq!(frame.socket(), target);
    assert_eq!(frame.bytes(), expected);
    node.written(frame);
}

fn control(
    node: &mut Node,
    now: Duration,
    socket: Socket,
    id: u32,
    command: Control,
    expected: Reply,
) {
    let request = number(id);
    let frame = node
        .sender_command(
            now,
            socket,
            SenderCommand::Control(request, command),
            || {
                let Reply::Reserved(lease) = expected else {
                    panic!("issued before admission")
                };
                (lease.slot, lease.token)
            },
        )
        .unwrap()
        .unwrap();
    written(node, frame, socket, &expected.encode(request));
}

fn activate(node: &mut Node, mode: Control) -> Lease {
    let lease = fixture_lease(1);
    control(node, START, SENDER, 1, mode, Reply::Reserved(lease));
    control(node, START, SENDER, 2, Control::Activate(lease), LIVE);
    lease
}

fn disconnect(node: &mut Node, now: Duration, socket: Socket) {
    if let Some(frame) = node.disconnect(now, socket).unwrap() {
        node.written(frame);
    }
}

#[test]
fn deadline_follows_pending_activation_attempts_detached_leases_and_idle_connections() {
    let mut s = opened(Grant::Anonymous);
    assert_eq!(s.deadline(), Some(seconds(15)));
    let lease = fixture_lease(1);
    control(&mut s, START, SENDER, 1, SINGLE, Reply::Reserved(lease));
    assert_eq!(s.deadline(), Some(seconds(30)));
    control(
        &mut s,
        seconds(1),
        SENDER,
        2,
        Control::Activate(lease),
        LIVE,
    );
    assert_eq!(s.deadline(), Some(seconds(46)));
    start(&mut s, seconds(2), RECEIVER, SHOP, fixture_route(lease, 1));
    assert_eq!(s.deadline(), Some(seconds(17)));
    s.reap(seconds(17));
    assert_eq!(s.drain_closed().collect::<Vec<_>>(), [RECEIVER]);
    disconnect(&mut s, seconds(17), RECEIVER);
    disconnect(&mut s, seconds(20), SENDER);
    assert_eq!(s.deadline(), Some(seconds(46)));
    s.reap(seconds(46));
    assert_eq!(s.deadline(), None);
}

#[test]
fn anonymous_charge_survives_detach_and_roaming_but_not_release_or_expiry() {
    let mut service = opened(Grant::Anonymous);
    control(&mut service, START, SENDER, 1, REUSABLE, FORBIDDEN);
    let lease = fixture_lease(1);
    control(
        &mut service,
        START,
        SENDER,
        2,
        SINGLE,
        Reply::Reserved(lease),
    );
    control(&mut service, START, SENDER, 3, SINGLE, THROTTLED);
    control(
        &mut service,
        START,
        SENDER,
        4,
        Control::Activate(lease),
        LIVE,
    );
    disconnect(&mut service, START, SENDER);
    let home = Socket(2);
    let away = Socket(3);
    service
        .open_sender(START, home, HOME, Grant::Anonymous)
        .unwrap();
    service
        .open_sender(START, away, SHOP, Grant::Anonymous)
        .unwrap();
    control(&mut service, START, home, 1, SINGLE, THROTTLED);
    control(
        &mut service,
        START,
        away,
        1,
        Control::Resume(lease, number(1)),
        LIVE,
    );
    control(&mut service, START, home, 2, SINGLE, THROTTLED);
    control(
        &mut service,
        START,
        away,
        2,
        SINGLE,
        Reply::Reserved(fixture_lease(2)),
    );
    control(
        &mut service,
        START,
        away,
        3,
        Control::Release(lease),
        Reply::Released,
    );
    control(
        &mut service,
        START,
        home,
        3,
        SINGLE,
        Reply::Reserved(fixture_lease(3)),
    );
    disconnect(&mut service, START, home);
    service
        .open_sender(START, Socket(4), HOME, Grant::Anonymous)
        .unwrap();
    control(
        &mut service,
        START,
        Socket(4),
        1,
        SINGLE,
        Reply::Reserved(fixture_lease(4)),
    );
    control(
        &mut service,
        seconds(30),
        away,
        4,
        SINGLE,
        Reply::Reserved(fixture_lease(5)),
    );
    control(
        &mut service,
        seconds(30),
        away,
        5,
        Control::Activate(fixture_lease(5)),
        LIVE,
    );
    disconnect(&mut service, seconds(30), away);
    service
        .open_sender(seconds(74), Socket(5), SHOP, Grant::Anonymous)
        .unwrap();
    control(&mut service, seconds(74), Socket(5), 1, SINGLE, THROTTLED);
    control(
        &mut service,
        seconds(75),
        Socket(5),
        2,
        SINGLE,
        Reply::Reserved(fixture_lease(6)),
    );
}

#[test]
fn account_limits_follow_the_issuer_and_account_across_devices_and_refresh() {
    let mut service = opened(account(1));
    let lease = activate(&mut service, REUSABLE);
    service
        .open_sender(START, Socket(2), SHOP, account(1))
        .unwrap();
    control(&mut service, START, Socket(2), 1, SINGLE, THROTTLED);
    service
        .open_sender(START, Socket(3), HOME, account(2))
        .unwrap();
    control(
        &mut service,
        START,
        Socket(3),
        1,
        REUSABLE,
        Reply::Reserved(fixture_lease(2)),
    );
    let other = Grant::Account {
        generation: 1,
        issuer: [8; 32],
        account: [1; 16],
        valid_until: seconds(100),
    };
    service.open_sender(START, Socket(4), HOME, other).unwrap();
    control(
        &mut service,
        START,
        Socket(4),
        1,
        REUSABLE,
        Reply::Rejected(Rejection::Full),
    );
    control(
        &mut service,
        START,
        Socket(4),
        2,
        SINGLE,
        Reply::Reserved(fixture_lease(3)),
    );
    assert_eq!(service.refresh(START, SENDER, other), Err(Error::Forbidden));
    control(
        &mut service,
        START,
        Socket(4),
        3,
        Control::Resume(lease, number(1)),
        Reply::Rejected(Rejection::LeaseLost),
    );
    control(
        &mut service,
        START,
        Socket(2),
        2,
        Control::Resume(lease, number(1)),
        LIVE,
    );
    disconnect(&mut service, START, SENDER);
    control(&mut service, START, Socket(2), 3, SINGLE, THROTTLED);
}

#[test]
fn verified_device_access_expires_on_live_socket_and_cannot_cross_deployments() {
    let device = |id, expiry| Grant::Device {
        principal: [id; 16],
        valid_until: seconds(expiry),
    };
    let mut official = node(Policy::Official);
    assert_eq!(
        official.open_sender(START, SENDER, HOME, device(1, 10)),
        Err(Error::Forbidden)
    );
    let mut service = node(Policy::SelfHosted {
        anonymous: Anonymous::Denied,
    });
    for grant in [Grant::Anonymous, account(1), device(1, 0)] {
        assert_eq!(
            service.open_sender(START, SENDER, HOME, grant),
            Err(Error::Forbidden)
        );
    }
    service
        .open_sender(START, SENDER, HOME, device(1, 10))
        .unwrap();
    let lease = activate(&mut service, REUSABLE);
    service
        .open_sender(START, Socket(2), SHOP, device(1, 100))
        .unwrap();
    control(&mut service, START, Socket(2), 1, SINGLE, THROTTLED);
    control(
        &mut service,
        seconds(10),
        SENDER,
        3,
        Control::Renew(lease),
        FORBIDDEN,
    );
    control(&mut service, seconds(10), SENDER, 4, SINGLE, FORBIDDEN);
    assert_eq!(
        service.refresh(seconds(10), SENDER, device(2, 100)),
        Err(Error::Forbidden)
    );
    service.refresh(seconds(10), SENDER, device(1, 20)).unwrap();
    control(
        &mut service,
        seconds(10),
        SENDER,
        5,
        Control::Renew(lease),
        LIVE,
    );
    control(
        &mut service,
        seconds(20),
        SENDER,
        6,
        Control::Release(lease),
        Reply::Released,
    );
    for (anonymous, expected) in [
        (Anonymous::Single, FORBIDDEN),
        (Anonymous::Both, Reply::Reserved(lease)),
    ] {
        let mut local = node(Policy::SelfHosted { anonymous });
        local
            .open_sender(START, SENDER, HOME, Grant::Anonymous)
            .unwrap();
        control(&mut local, START, SENDER, 1, REUSABLE, expected);
    }
}

fn fixture_route(lease: Lease, id: u8) -> Route {
    Route {
        lease,
        attempt: AttemptId::new([id; 16]).unwrap(),
    }
}

fn start(service: &mut Node, now: Duration, receiver: Socket, source: SourceBucket, route: Route) {
    service.open_receiver(now, receiver, source).unwrap();
    let frame = service
        .join_command(
            now,
            receiver,
            JoinCommand::Join(route.lease.slot, POINT),
            || route.attempt,
        )
        .unwrap();
    written(
        service,
        frame,
        SENDER,
        &SenderEvent::Incoming(POINT).encode(route),
    );
}

fn respond(
    service: &mut Node,
    now: Duration,
    route: Route,
    response: Response<'_>,
) -> Option<Frame> {
    service
        .sender_command(
            now,
            SENDER,
            SenderCommand::Routed(route, response),
            || unreachable!(),
        )
        .unwrap()
}

fn answer(service: &mut Node, now: Duration, receiver: Socket, source: SourceBucket, route: Route) {
    start(service, now, receiver, source, route);
    let frame = respond(service, now, route, Response::Answer(POINT)).unwrap();
    written(
        service,
        frame,
        receiver,
        &JoinEvent::Answered(route.attempt, POINT).encode(),
    );
}

fn submit(service: &mut Node, now: Duration, receiver: Socket, source: SourceBucket, route: Route) {
    answer(service, now, receiver, source, route);
    let proof = service
        .join_command(now, receiver, JoinCommand::Prove(TAG), || unreachable!())
        .unwrap();
    written(
        service,
        proof,
        SENDER,
        &SenderEvent::Proof(TAG).encode(route),
    );
}

fn refused(
    service: &mut Node,
    now: Duration,
    receiver: Socket,
    source: SourceBucket,
    slot: Slot,
    reason: Refusal,
) {
    service.open_receiver(now, receiver, source).unwrap();
    let frame = service
        .join_command(now, receiver, JoinCommand::Join(slot, POINT), || {
            panic!("unexpected attempt")
        })
        .unwrap();
    written(
        service,
        frame,
        receiver,
        &JoinEvent::Refused(reason).encode(),
    );
    disconnect(service, now, receiver);
}

#[test]
fn empty_probes_count_before_lookup_and_do_not_block_receipts_or_recovery() {
    let mut service = opened(account(1));
    let lease = activate(&mut service, REUSABLE);
    let route = fixture_route(lease, 1);
    submit(&mut service, START, RECEIVER, SHOP, route);
    disconnect(&mut service, START, RECEIVER);
    for i in 2..=6 {
        refused(
            &mut service,
            START,
            Socket(20 + i),
            SHOP,
            Slot::new(u16::try_from(i).unwrap()).unwrap(),
            Refusal::Unavailable,
        );
    }
    for slot in [fixture_lease(7).slot, fixture_lease(8).slot] {
        refused(
            &mut service,
            START,
            Socket(40 + u64::from(slot.index())),
            SHOP,
            slot,
            Refusal::RateLimited,
        );
    }
    refused(
        &mut service,
        START,
        Socket(50),
        HOME,
        fixture_lease(7).slot,
        Refusal::Unavailable,
    );
    let next = Socket(60);
    service.open_receiver(START, next, SHOP).unwrap();
    let frame = service
        .join_command(
            START,
            next,
            JoinCommand::Rejoin(lease.slot, route.attempt),
            || unreachable!(),
        )
        .unwrap();
    written(
        &mut service,
        frame,
        SENDER,
        &SenderEvent::Reconnecting.encode(route),
    );
    let frame = respond(&mut service, START, route, Response::SupplyProof(TAG)).unwrap();
    written(
        &mut service,
        frame,
        next,
        &JoinEvent::RecoveryProof(TAG).encode(),
    );
    let frame = service
        .join_command(
            START,
            next,
            JoinCommand::Acknowledge(TAG),
            || unreachable!(),
        )
        .unwrap();
    written(
        &mut service,
        frame,
        SENDER,
        &SenderEvent::Receipt(TAG).encode(route),
    );
    assert!(respond(&mut service, START, route, Response::Finish).is_none());
}

#[test]
fn repeated_missing_proofs_cool_down_only_the_source_without_penalizing_sender_loss() {
    let mut service = opened(account(1));
    let lease = activate(&mut service, REUSABLE);
    answer(&mut service, START, RECEIVER, SHOP, fixture_route(lease, 1));
    disconnect(&mut service, START, RECEIVER);
    disconnect(&mut service, START, RECEIVER);
    let receiver = Socket(11);
    answer(&mut service, START, receiver, SHOP, fixture_route(lease, 2));
    refused(
        &mut service,
        seconds(15),
        Socket(12),
        SHOP,
        lease.slot,
        Refusal::RateLimited,
    );
    disconnect(&mut service, seconds(15), receiver);
    service
        .open_receiver(seconds(15), Socket(13), HOME)
        .unwrap();
    let frame = service
        .join_command(
            seconds(15),
            Socket(13),
            JoinCommand::Join(lease.slot, POINT),
            || fixture_route(lease, 3).attempt,
        )
        .unwrap();
    assert_eq!(frame.socket(), SENDER);
    service.written(frame);
    control(
        &mut service,
        seconds(40),
        SENDER,
        3,
        Control::Renew(lease),
        LIVE,
    );
    refused(
        &mut service,
        seconds(59),
        Socket(14),
        SHOP,
        lease.slot,
        Refusal::RateLimited,
    );
    start(
        &mut service,
        seconds(60),
        Socket(15),
        SHOP,
        fixture_route(lease, 4),
    );
}

#[test]
fn occupied_slow_writer_does_not_advance_a_route_or_lose_a_lease() {
    let mut service = opened(account(1));
    let lease = activate(&mut service, REUSABLE);
    let route = fixture_route(lease, 1);
    start(&mut service, START, RECEIVER, SHOP, route);
    let mut pending = Vec::new();
    while let Some(frame) = service.traffic.queue(
        START,
        RECEIVER,
        Event::Forwarded(route.attempt),
        JoinEvent::RecoveryProof(TAG).encode(),
    ) {
        pending.push(frame);
    }
    let reply = SenderCommand::Routed(route, Response::Answer(POINT));
    assert!(matches!(
        service.sender_command(START, SENDER, reply, || unreachable!()),
        Err(Error::Backpressure(RECEIVER))
    ));
    service.written(pending.pop().unwrap());
    let frame = respond(&mut service, START, route, Response::Answer(POINT)).unwrap();
    written(
        &mut service,
        frame,
        RECEIVER,
        &JoinEvent::Answered(route.attempt, POINT).encode(),
    );
    disconnect(&mut service, START, RECEIVER);
    for old in pending {
        service.written(old);
    }
    control(&mut service, START, SENDER, 3, Control::Renew(lease), LIVE);
}

#[test]
fn reusable_pickup_survives_half_an_hour_and_multiple_pickups_on_one_network() {
    let mut service = opened(account(1));
    let lease = activate(&mut service, REUSABLE);
    let probe = SourceBucket::V4(Ipv4Addr::new(192, 0, 2, 3));
    for step in 1..=60 {
        let now = seconds(30 * u64::from(step));
        control(
            &mut service,
            now,
            SENDER,
            step + 2,
            Control::Renew(lease),
            LIVE,
        );
        let socket = Socket(100 + u64::from(step));
        if step <= 4 {
            let route = fixture_route(lease, u8::try_from(100 + step).unwrap());
            submit(&mut service, now, socket, probe, route);
            let refusal = respond(
                &mut service,
                now,
                route,
                Response::Refuse(Refusal::Unavailable),
            )
            .unwrap();
            assert_eq!(refusal.event(), Event::Refused(Refusal::Unavailable));
            service.written(refusal);
            disconnect(&mut service, now, socket);
        } else {
            refused(
                &mut service,
                now,
                socket,
                probe,
                lease.slot,
                Refusal::RateLimited,
            );
        }
    }
    let now = seconds(1800);
    for id in 1..=4 {
        let route = fixture_route(lease, id);
        let receiver = Socket(10 + u64::from(id));
        submit(&mut service, now, receiver, SHOP, route);
        let body = Delivery(&alloc::vec![0; crate::MAX_DELIVERY]);
        let frame = respond(&mut service, now, route, Response::Deliver(body)).unwrap();
        written(
            &mut service,
            frame,
            receiver,
            &JoinEvent::Delivered(body).encode(),
        );
        let frame = service
            .join_command(
                now,
                receiver,
                JoinCommand::Acknowledge(TAG),
                || unreachable!(),
            )
            .unwrap();
        written(
            &mut service,
            frame,
            SENDER,
            &SenderEvent::Receipt(TAG).encode(route),
        );
        assert!(respond(&mut service, now, route, Response::Finish).is_none());
        disconnect(&mut service, now, receiver);
    }
}

#[test]
fn idle_or_terminal_sockets_cannot_restart_or_double_release_capacity() {
    let mut service = Service::new(Policy::Official, Quotas::default());
    service
        .open_sender(START, SENDER, HOME, Grant::Anonymous)
        .unwrap();
    service.open_receiver(START, RECEIVER, HOME).unwrap();
    assert_eq!(
        service.open_receiver(START, SENDER, SHOP),
        Err(Error::DuplicateSocket)
    );
    let join = JoinCommand::Join(fixture_lease(1).slot, POINT);
    let refused = service
        .join_command(START, RECEIVER, join, || unreachable!())
        .unwrap();
    assert!(matches!(
        service.join_command(START, RECEIVER, join, || unreachable!()),
        Err(Error::Closing)
    ));
    service.written(refused);
    for _ in 0..2 {
        assert!(service.disconnect(START, RECEIVER).unwrap().is_none());
    }
    let idle = Socket(11);
    service.open_receiver(START, idle, SHOP).unwrap();
    assert!(matches!(
        service.join_command(FIRST_COMMAND, idle, join, || unreachable!()),
        Err(Error::Closing)
    ));
    service.reap(FIRST_COMMAND);
    service.reap(seconds(100));
    assert_eq!(
        service.drain_closed().collect::<Vec<_>>(),
        [RECEIVER, SENDER, idle]
    );
}

#[test]
fn control_backpressure_defers_issuance_and_does_not_consume_request_numbers() {
    let mut service = opened(account(1));
    let mut pending = Vec::new();
    let mut id = 1;
    loop {
        let command = SenderCommand::Control(number(id), Control::Renew(fixture_lease(1)));
        match service.sender_command(START, SENDER, command, || unreachable!()) {
            Ok(Some(frame)) => pending.push(frame),
            Err(Error::Backpressure(SENDER)) => break,
            _ => panic!("unexpected response"),
        }
        id += 1;
    }
    let command = SenderCommand::Control(number(id), SINGLE);
    assert!(matches!(
        service.sender_command(START, SENDER, command, || unreachable!()),
        Err(Error::Backpressure(SENDER))
    ));
    service.written(pending.remove(0));
    control(
        &mut service,
        START,
        SENDER,
        id,
        SINGLE,
        Reply::Reserved(fixture_lease(1)),
    );
    disconnect(&mut service, START, SENDER);
    for frame in pending {
        service.written(frame);
    }
}
