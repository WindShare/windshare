use super::*;
use crate::{
    Recovery,
    hibernation::{LimitKey, RecoveryError, Restored},
};

const LOST: Reply = Reply::Rejected(Rejection::LeaseLost);
const NEW: Socket = Socket(2);
const OTHER: Socket = Socket(11);

#[derive(Default)]
struct Store {
    leases: BTreeMap<Slot, Vec<u8>>,
    limits: BTreeMap<LimitKey, Vec<u8>>,
    live: BTreeMap<Socket, Vec<u8>>,
}

impl Store {
    fn save(&mut self, service: &mut Service, now: Duration, live: &[Socket]) {
        let changes = service.checkpoint(now).unwrap();
        for (slot, row) in changes.leases {
            if let Some(bytes) = row {
                self.leases.insert(slot, bytes);
            } else {
                self.leases.remove(&slot);
            }
        }
        for limit in changes.limits {
            self.limits.insert(limit.key, limit.bytes);
        }
        self.live.extend(changes.attachments);
        self.live.retain(|s, _| live.contains(s));
        assert_eq!(self.live.len(), live.len());
    }

    fn restore(&self, now: Duration) -> Result<Restored, RecoveryError> {
        Service::restore(
            now,
            Policy::Official,
            quotas(),
            self.leases
                .iter()
                .map(|(&slot, row)| (slot, row.as_slice())),
            self.limits.iter().map(|(&key, row)| (key, row.as_slice())),
            self.live
                .iter()
                .map(|(&s, bytes)| (s, Some(bytes.as_slice()))),
        )
    }

    fn wake(&self, now: Duration) -> Service {
        let restored = self.restore(now).unwrap();
        assert!(restored.departures.is_empty());
        assert_eq!(restored.report.rejected_sockets, 0);
        assert_eq!(restored.report.restored_sockets, self.live.len());
        restored.service
    }
}

fn routed(
    service: &mut Service,
    now: Duration,
    socket: Socket,
    route: Route,
    response: Response<'_>,
    expected: JoinEvent<'_>,
) {
    let frame = service
        .sender_command(
            now,
            socket,
            SenderCommand::Routed(route, response),
            || unreachable!(),
        )
        .unwrap()
        .unwrap();
    written(service, frame, OTHER, &expected.encode());
}

#[test]
fn wake_preserves_control_cursor_original_window_and_quota_charge() {
    let mut s = opened(Grant::Anonymous);
    let mut store = Store::default();
    let lease = fixture_lease(1);
    control(&mut s, START, SENDER, 1, SINGLE, Reply::Reserved(lease));
    store.save(&mut s, START, &[SENDER]);
    let mut s = store.wake(seconds(10));
    control(
        &mut s,
        seconds(10),
        SENDER,
        2,
        Control::Activate(lease),
        LIVE,
    );
    control(&mut s, seconds(10), SENDER, 3, SINGLE, THROTTLED);
    store.save(&mut s, seconds(10), &[SENDER]);
    let mut s = store.wake(seconds(20));
    assert!(matches!(
        s.sender_command(
            seconds(20),
            SENDER,
            SenderCommand::Control(number(3), Control::Release(lease)),
            || unreachable!()
        ),
        Err(Error::OutOfOrder)
    ));
    for (n, time) in [(4, 40), (5, 80)] {
        control(
            &mut s,
            seconds(time),
            SENDER,
            n,
            Control::Renew(lease),
            LIVE,
        );
        store.save(&mut s, seconds(time), &[SENDER]);
        s = store.wake(seconds(time + 10));
    }
    let now = seconds(110);
    s.open_sender(now, NEW, SHOP, Grant::Anonymous).unwrap();
    control(
        &mut s,
        now,
        NEW,
        1,
        Control::Resume(lease, number(8)),
        Reply::Live {
            ttl_seconds: NonZeroU16::new(20).unwrap(),
        },
    );
    store.save(&mut s, now, &[SENDER, NEW]);
    let mut s = store.wake(seconds(120));
    control(&mut s, seconds(120), SENDER, 6, SINGLE, THROTTLED);
    control(
        &mut s,
        seconds(120),
        SENDER,
        7,
        Control::Resume(lease, number(8)),
        LOST,
    );
    control(
        &mut s,
        seconds(120),
        SENDER,
        8,
        Control::Release(lease),
        LOST,
    );
    disconnect(&mut s, seconds(120), SENDER);
    store.save(&mut s, seconds(120), &[NEW]);
    let restored = store.restore(seconds(130)).unwrap();
    assert_eq!(restored.report.expired_leases, 1);
    let mut s = restored.service;
    control(&mut s, seconds(130), NEW, 2, Control::Renew(lease), LOST);
    store.save(&mut s, seconds(130), &[NEW]);
    assert!(store.leases.is_empty());
}

#[test]
fn live_handshake_resumes_in_place_and_snapshots_are_payload_independent() {
    fn through_delivery(fill: u8) -> Store {
        let mut s = opened(account(1));
        let lease = activate(&mut s, REUSABLE);
        let route = fixture_route(lease, 8);
        let mut store = Store::default();
        s.open_receiver(START, RECEIVER, SHOP).unwrap();
        let both = &[SENDER, RECEIVER];
        store.save(&mut s, START, both);
        let mut s = store.wake(seconds(1));
        let join = s
            .join_command(
                seconds(1),
                RECEIVER,
                JoinCommand::Join(lease.slot, &[fill; 32]),
                || route.attempt,
            )
            .unwrap();
        assert!(matches!(
            s.checkpoint(seconds(1)),
            Err(RecoveryError::Unsettled)
        ));
        s.written(join);
        store.save(&mut s, seconds(1), both);
        let mut s = store.wake(seconds(2));
        let reply = respond(&mut s, seconds(2), route, Response::Answer(&[fill; 32])).unwrap();
        s.written(reply);
        store.save(&mut s, seconds(2), both);
        let mut s = store.wake(seconds(3));
        let proof = s
            .join_command(
                seconds(3),
                RECEIVER,
                JoinCommand::Prove(&[fill; 32]),
                || unreachable!(),
            )
            .unwrap();
        s.written(proof);
        store.save(&mut s, seconds(3), both);
        let mut s = store.wake(seconds(4));
        let delivery = Delivery(&alloc::vec![fill; crate::MAX_DELIVERY]);
        let frame = respond(&mut s, seconds(4), route, Response::Deliver(delivery)).unwrap();
        written(
            &mut s,
            frame,
            RECEIVER,
            &JoinEvent::Delivered(delivery).encode(),
        );
        store.save(&mut s, seconds(4), both);
        store
    }
    let first = through_delivery(0x71);
    let second = through_delivery(0xe8);
    assert!(
        first.leases == second.leases && first.limits == second.limits && first.live == second.live
    );
    let mut s = first.wake(seconds(15));
    let route = fixture_route(fixture_lease(1), 8);
    let receipt = s
        .join_command(
            seconds(15),
            RECEIVER,
            JoinCommand::Acknowledge(TAG),
            || unreachable!(),
        )
        .unwrap();
    written(
        &mut s,
        receipt,
        SENDER,
        &SenderEvent::Receipt(TAG).encode(route),
    );
    assert!(respond(&mut s, seconds(15), route, Response::Finish).is_none());
    assert!(matches!(
        s.checkpoint(seconds(15)),
        Err(RecoveryError::Unsettled)
    ));
    assert_eq!(s.drain_closed().collect::<Vec<_>>(), [RECEIVER]);
}

#[test]
fn lost_sender_suspends_only_submitted_routes_without_extending_recovery() {
    let mut s = opened(account(1));
    let lease = activate(&mut s, REUSABLE);
    let route = fixture_route(lease, 6);
    submit(&mut s, START, RECEIVER, SHOP, route);
    let early = fixture_route(lease, 7);
    answer(&mut s, START, Socket(14), SHOP, early);
    let mut store = Store::default();
    store.save(&mut s, START, &[RECEIVER, Socket(14)]);
    let restored = store.restore(seconds(4)).unwrap();
    assert_eq!(restored.report.detached_leases, 1);
    assert!(restored.departures.is_empty());
    let mut s = restored.service;
    assert_eq!(s.drain_closed().collect::<Vec<_>>(), [RECEIVER, Socket(14)]);
    store.save(&mut s, seconds(4), &[]);
    let now = seconds(10);
    let mut s = store.wake(now);
    s.open_sender(now, NEW, HOME, account(1)).unwrap();
    control(&mut s, now, NEW, 1, REUSABLE, THROTTLED);
    control(&mut s, now, NEW, 2, Control::Resume(lease, number(2)), LIVE);
    disconnect(&mut s, now, SENDER);
    s.open_receiver(now, Socket(15), SHOP).unwrap();
    let join = s
        .join_command(
            now,
            Socket(15),
            JoinCommand::Rejoin(lease.slot, early.attempt),
            || unreachable!(),
        )
        .unwrap();
    written(
        &mut s,
        join,
        Socket(15),
        &JoinEvent::Refused(Refusal::Unavailable).encode(),
    );
    assert_eq!(s.drain_closed().collect::<Vec<_>>(), [Socket(15)]);
    disconnect(&mut s, now, Socket(15));
    s.open_receiver(now, OTHER, SHOP).unwrap();
    let join = s
        .join_command(
            now,
            OTHER,
            JoinCommand::Rejoin(lease.slot, route.attempt),
            || unreachable!(),
        )
        .unwrap();
    written(&mut s, join, NEW, &SenderEvent::Reconnecting.encode(route));
    store.save(&mut s, now, &[NEW, OTHER]);
    let now = seconds(22);
    let mut s = store.wake(now);
    let delivery = Delivery(&[6; 80]);
    assert!(matches!(
        s.sender_command(
            now,
            NEW,
            SenderCommand::Routed(route, Response::Deliver(delivery)),
            || unreachable!()
        ),
        Err(Error::OutOfOrder)
    ));
    routed(
        &mut s,
        now,
        NEW,
        route,
        Response::SupplyProof(TAG),
        JoinEvent::RecoveryProof(TAG),
    );
    let recovery = Recovery(&[9; 36]);
    let frame = s
        .join_command(
            now,
            OTHER,
            JoinCommand::Recover(recovery),
            || unreachable!(),
        )
        .unwrap();
    written(
        &mut s,
        frame,
        NEW,
        &SenderEvent::Request(recovery).encode(route),
    );
    routed(
        &mut s,
        now,
        NEW,
        route,
        Response::Deliver(delivery),
        JoinEvent::Delivered(delivery),
    );
    store.save(&mut s, now, &[NEW, OTHER]);
    let restored = store.restore(seconds(45)).unwrap();
    assert_eq!(restored.report.expired_leases, 0);
    assert_eq!(restored.report.rejected_sockets, 1);
    let mut s = restored.service;
    assert_eq!(s.drain_closed().collect::<Vec<_>>(), [OTHER]);
    control(&mut s, seconds(45), NEW, 3, Control::Renew(lease), LIVE);
}

#[test]
fn release_reuse_and_late_callbacks_do_not_cross_lease_identity() {
    let mut s = opened(account(1));
    let old = activate(&mut s, REUSABLE);
    let mut store = Store::default();
    let old_route = fixture_route(old, 9);
    submit(&mut s, START, RECEIVER, SHOP, old_route);
    store.save(&mut s, START, &[SENDER, RECEIVER]);
    let stale = store.live[&RECEIVER].clone();
    let now = seconds(10);
    let mut s = store.wake(now);
    control(
        &mut s,
        now,
        SENDER,
        3,
        Control::Release(old),
        Reply::Released,
    );
    assert_eq!(s.drain_closed().collect::<Vec<_>>(), [RECEIVER]);
    disconnect(&mut s, now, RECEIVER);
    store.save(&mut s, now, &[SENDER]);
    assert!(store.leases.is_empty());
    let mut s = store.wake(now);
    s.open_sender(now, NEW, HOME, account(1)).unwrap();
    let new = Lease {
        slot: old.slot,
        token: fixture_lease(2).token,
    };
    control(&mut s, now, NEW, 1, REUSABLE, Reply::Reserved(new));
    control(&mut s, now, NEW, 2, Control::Activate(new), LIVE);
    store.save(&mut s, now, &[SENDER, NEW]);
    store.live.insert(RECEIVER, stale);
    let mut s = store.restore(now).unwrap().service;
    assert_eq!(s.drain_closed().collect::<Vec<_>>(), [RECEIVER]);
    control(&mut s, now, SENDER, 4, Control::Renew(old), LOST);
    control(&mut s, now, SENDER, 5, Control::Release(old), LOST);
    control(
        &mut s,
        now,
        SENDER,
        6,
        Control::Resume(old, number(99)),
        LOST,
    );
    assert!(matches!(
        s.sender_command(
            now,
            SENDER,
            SenderCommand::Routed(old_route, Response::Finish),
            || unreachable!()
        ),
        Err(Error::OutOfOrder)
    ));
    disconnect(&mut s, now, SENDER);
    disconnect(&mut s, now, RECEIVER);
    assert_eq!(s.checkpoint(now).unwrap().leases.len(), 0);
    control(&mut s, now, NEW, 3, Control::Renew(new), LIVE);
}

#[test]
fn interrupted_handshakes_depart_once_and_their_cooldown_survives_wake() {
    let mut s = opened(account(1));
    let lease = activate(&mut s, REUSABLE);
    let mut store = Store::default();
    for id in 1..=2 {
        let route = fixture_route(lease, id);
        let now = seconds(u64::from(id));
        answer(&mut s, now, Socket(20 + u64::from(id)), SHOP, route);
        store.save(&mut s, now, &[SENDER]);
        let mut restored = store.restore(now).unwrap();
        assert_eq!(restored.report.lost_receivers, 1);
        assert_eq!(restored.departures.len(), 1);
        let frame = restored.departures.pop().unwrap();
        written(
            &mut restored.service,
            frame,
            SENDER,
            &SenderEvent::Departed.encode(route),
        );
        store.save(&mut restored.service, now, &[SENDER]);
        s = store.wake(now);
    }
    refused(
        &mut s,
        seconds(3),
        RECEIVER,
        SHOP,
        lease.slot,
        Refusal::RateLimited,
    );
    start(&mut s, seconds(3), OTHER, HOME, fixture_route(lease, 3));
}

#[test]
fn repeated_sleep_does_not_recharge_connections_or_write_unrelated_rows() {
    let mut s = opened(account(1));
    let lease = activate(&mut s, REUSABLE);
    let mut store = Store::default();
    store.save(&mut s, START, &[SENDER]);
    for step in 1..=60 {
        let now = seconds(u64::from(step) * 30);
        s = store.wake(now);
        control(&mut s, now, SENDER, step + 2, Control::Renew(lease), LIVE);
        let changes = s.checkpoint(now).unwrap();
        assert!(changes.limits.is_empty());
        assert_eq!(changes.leases.len(), 1);
        let (slot, row) = changes.leases.into_iter().next().unwrap();
        assert_eq!(slot, lease.slot);
        store.leases.insert(slot, row.unwrap());
        assert_eq!(changes.attachments.len(), 1);
        store.live.extend(changes.attachments);
    }
    let now = seconds(1800);
    submit(&mut s, now, RECEIVER, SHOP, fixture_route(lease, 1));
    store.save(&mut s, now, &[SENDER, RECEIVER]);
    let mut s = store.wake(now);
    submit(&mut s, now, OTHER, SHOP, fixture_route(lease, 2));
}

#[test]
fn a_missing_receiver_after_proof_never_cancels_or_restarts_delivery() {
    let mut s = opened(account(1));
    let lease = activate(&mut s, REUSABLE);
    let route = fixture_route(lease, 9);
    let mut store = Store::default();
    submit(&mut s, START, RECEIVER, SHOP, route);
    store.save(&mut s, START, &[SENDER]);
    let mut s = store.wake(seconds(4));
    store.save(&mut s, seconds(4), &[SENDER]);
    let now = seconds(14);
    let mut s = store.wake(now);
    s.open_receiver(now, OTHER, SHOP).unwrap();
    let join = s
        .join_command(
            now,
            OTHER,
            JoinCommand::Rejoin(lease.slot, route.attempt),
            || unreachable!(),
        )
        .unwrap();
    written(
        &mut s,
        join,
        SENDER,
        &SenderEvent::Reconnecting.encode(route),
    );
    disconnect(&mut s, now, RECEIVER);
    store.save(&mut s, now, &[SENDER, OTHER]);
    let mut s = store.wake(seconds(24));
    routed(
        &mut s,
        seconds(24),
        SENDER,
        route,
        Response::SupplyProof(TAG),
        JoinEvent::RecoveryProof(TAG),
    );
}

#[test]
fn policy_changes_retire_only_disallowed_leases_and_recheck_live_grants() {
    let policy = Policy::SelfHosted {
        anonymous: Anonymous::Both,
    };
    let device = |valid_until| Grant::Device {
        principal: [3; 16],
        valid_until,
    };
    let mut s = node(policy);
    s.open_sender(START, SENDER, HOME, Grant::Anonymous)
        .unwrap();
    let anonymous = activate(&mut s, REUSABLE);
    let owned = fixture_lease(2);
    s.open_sender(START, NEW, HOME, device(seconds(2))).unwrap();
    control(&mut s, START, NEW, 1, REUSABLE, Reply::Reserved(owned));
    control(&mut s, START, NEW, 2, Control::Activate(owned), LIVE);
    let mut store = Store::default();
    store.save(&mut s, START, &[SENDER, NEW]);
    s.refresh(seconds(1), NEW, device(seconds(60))).unwrap();
    store.save(&mut s, seconds(1), &[SENDER, NEW]);
    let now = seconds(10);
    let restored = Service::restore(
        now,
        Policy::SelfHosted {
            anonymous: Anonymous::Single,
        },
        quotas(),
        store.leases.iter().map(|(&key, row)| (key, row.as_slice())),
        store.limits.iter().map(|(&key, row)| (key, row.as_slice())),
        store
            .live
            .iter()
            .map(|(&s, bytes)| (s, Some(bytes.as_slice()))),
    )
    .unwrap();
    assert_eq!(restored.report.revoked_leases, 1);
    let mut s = restored.service;
    let changes = s.checkpoint(now).unwrap();
    assert_eq!(changes.leases, [(anonymous.slot, None)]);
    control(&mut s, now, NEW, 3, Control::Renew(owned), LIVE);
    control(&mut s, now, SENDER, 3, Control::Renew(anonymous), LOST);
    control(&mut s, now, SENDER, 4, REUSABLE, FORBIDDEN);
}

#[test]
fn discarded_sockets_do_not_grant_a_fresh_scan_budget() {
    let mut s = node(Policy::Official);
    let mut store = Store::default();
    for id in 1..=6 {
        refused(
            &mut s,
            START,
            Socket(u64::from(id)),
            SHOP,
            fixture_lease(id).slot,
            Refusal::Unavailable,
        );
    }
    assert_eq!(s.drain_closed().count(), 6);
    store.save(&mut s, START, &[]);
    assert!(store.leases.is_empty());
    let mut s = store.wake(seconds(10));
    refused(
        &mut s,
        seconds(10),
        RECEIVER,
        SHOP,
        fixture_lease(7).slot,
        Refusal::RateLimited,
    );
    let mut s = store.wake(seconds(60));
    refused(
        &mut s,
        seconds(60),
        OTHER,
        SHOP,
        fixture_lease(7).slot,
        Refusal::Unavailable,
    );
}

#[test]
fn stale_grants_missing_attachments_and_idle_sockets_do_not_keep_slots_bound() {
    let mut s = opened(Grant::Account {
        generation: 1,
        issuer: [9; 32],
        account: [1; 16],
        valid_until: seconds(12),
    });
    let lease = activate(&mut s, REUSABLE);
    s.open_sender(START, NEW, HOME, Grant::Anonymous).unwrap();
    let reserved = fixture_lease(2);
    control(&mut s, START, NEW, 1, SINGLE, Reply::Reserved(reserved));
    s.open_receiver(START, RECEIVER, SHOP).unwrap();
    let mut store = Store::default();
    store.save(&mut s, START, &[SENDER, NEW, RECEIVER]);
    store.live.insert(NEW, store.live[&SENDER].clone());
    let restored = store.restore(FIRST_COMMAND).unwrap();
    assert_eq!(restored.report.abandoned_reservations, 1);
    assert_eq!(restored.report.detached_leases, 1);
    let mut s = restored.service;
    assert_eq!(
        s.drain_closed().collect::<Vec<_>>(),
        [SENDER, NEW, RECEIVER]
    );
    store.save(&mut s, FIRST_COMMAND, &[]);
    assert_eq!(store.leases.len(), 1);
    let mut s = store.wake(seconds(20));
    s.open_sender(seconds(20), Socket(3), SHOP, account(2))
        .unwrap();
    control(
        &mut s,
        seconds(20),
        Socket(3),
        1,
        Control::Resume(lease, number(1)),
        LOST,
    );
    s.open_sender(seconds(20), Socket(4), SHOP, account(1))
        .unwrap();
    control(
        &mut s,
        seconds(20),
        Socket(4),
        1,
        Control::Resume(lease, number(1)),
        LIVE,
    );
}

#[test]
fn ambiguous_or_corrupt_authority_fails_closed() {
    let mut s = opened(account(1));
    let lease = activate(&mut s, REUSABLE);
    let mut store = Store::default();
    store.save(&mut s, START, &[SENDER]);
    let bytes = store.leases[&lease.slot].as_slice();
    for rows in [
        alloc::vec![(lease.slot, bytes), (lease.slot, bytes)],
        alloc::vec![(fixture_lease(2).slot, bytes)],
        alloc::vec![(lease.slot, &bytes[..bytes.len() - 1])],
        alloc::vec![(lease.slot, &[0; 8192][..])],
    ] {
        assert!(matches!(
            Service::restore(START, Policy::Official, quotas(), rows, [], []),
            Err(RecoveryError::InvalidLease)
        ));
    }
    assert!(matches!(
        Service::restore(
            START,
            Policy::Official,
            quotas(),
            [],
            [],
            [(SENDER, None); 2]
        ),
        Err(RecoveryError::DuplicateSocket)
    ));
    store.live.insert(SENDER, Vec::new());
    let restored = store.restore(START).unwrap();
    assert_eq!(restored.report.rejected_sockets, 1);
    assert_eq!(restored.report.detached_leases, 1);
    store.limits.insert(LimitKey::Sender(HOME), Vec::new());
    assert!(matches!(
        store.restore(START),
        Err(RecoveryError::InvalidLimit)
    ));
}
