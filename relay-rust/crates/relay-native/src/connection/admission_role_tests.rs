use super::*;
use crate::{
    config::CONNECTION_ATTEMPTS,
    node::access::{Policy, Service},
    test_support::{Fixture, connection},
};
use std::net::Ipv4Addr;

const LOCAL: IpAddr = IpAddr::V4(Ipv4Addr::LOCALHOST);
const OTHER: IpAddr = IpAddr::V4(Ipv4Addr::new(192, 0, 2, 1));

fn capacity(slots: usize) -> Arc<Capacity> {
    Capacity::new(
        ConnectionLimits {
            senders: slots,
            receivers: slots,
            senders_per_source: 1,
            receivers_per_source: 1,
            ..ConnectionLimits::default()
        },
        CONNECTION_ATTEMPTS,
        UnixMillis(0),
    )
    .unwrap()
}

fn open(
    capacity: &Arc<Capacity>,
    source: IpAddr,
    id: u64,
    frame: &[u8],
) -> Result<Arc<Admission>, Refusal> {
    let lease = capacity.accept(
        source,
        connection(id),
        UnixMillis(0),
        AdmissionPriority::Authenticated,
    )?;
    lease.inspect(frame)?;
    Ok(lease)
}

#[test]
fn saturation_is_independent_in_both_directions_and_per_source() {
    let fixture = Fixture::new();
    let register = fixture.bytes("registerInitB64");
    let join = fixture.bytes("joinB64");
    let cap = capacity(2);
    let sender = open(&cap, LOCAL, 1, &register).unwrap();
    assert!(matches!(
        open(&cap, LOCAL, 2, &register),
        Err(Refusal::Source(Pool::Sender))
    ));
    let second = open(&cap, OTHER, 3, &register).unwrap();
    assert!(matches!(
        open(&cap, OTHER, 4, &register),
        Err(Refusal::Global(Pool::Sender))
    ));
    let receiver = open(&cap, LOCAL, 5, &join).unwrap();
    assert!(matches!(
        open(&cap, LOCAL, 6, &join),
        Err(Refusal::Source(Pool::Receiver))
    ));
    let peer = open(&cap, OTHER, 7, &join).unwrap();
    assert!(matches!(
        open(&cap, OTHER, 8, &join),
        Err(Refusal::Global(Pool::Receiver))
    ));
    let stop = open(&cap, OTHER, 9, &fixture.bytes("stopInitB64")).unwrap();
    receiver.inspect(&register).unwrap();
    sender.inspect(&join).unwrap();
    let usage = cap.snapshot();
    assert_eq!(
        (
            usage.senders.in_use,
            usage.receivers.in_use,
            usage.controls.in_use
        ),
        (2, 2, 1)
    );
    assert_eq!((usage.senders.refusals, usage.receivers.refusals), (2, 2));
    drop(sender);
    let replacement = open(&cap, LOCAL, 10, &register).unwrap();
    drop((receiver, second, peer, stop, replacement));
    let state = cap.state.lock().unwrap();
    assert_eq!(state.public, Usage::default());
    assert_eq!(state.total, Usage::default());
    assert!(state.sources.is_empty());
    drop(state);
}

#[test]
fn public_ceiling_reserves_joins_without_raising_the_operator_limit() {
    let cap = Capacity::new(
        ConnectionLimits::default(),
        CONNECTION_ATTEMPTS,
        UnixMillis(0),
    )
    .unwrap();
    let service = Service::default();
    service
        .configure(Policy {
            public_connections: 64,
            ..Policy::default()
        })
        .unwrap();
    assert!(cap.access.set(service).is_ok());
    let fixture = Fixture::new();
    let register = fixture.bytes("registerInitB64");
    let join = fixture.bytes("joinB64");
    let mut held: Vec<_> = (1..=48)
        .map(|id| open(&cap, LOCAL, id, &register).unwrap())
        .collect();
    assert!(matches!(
        open(&cap, LOCAL, 49, &register),
        Err(Refusal::PublicBusiness)
    ));
    held.extend((50..66).map(|id| open(&cap, LOCAL, id, &join).unwrap()));
    assert!(matches!(
        open(&cap, LOCAL, 66, &join),
        Err(Refusal::PublicBusiness)
    ));
    let snapshot = cap.snapshot();
    assert_eq!(snapshot.senders.authenticated_limit, 48);
    assert_eq!(snapshot.receivers.authenticated_limit, 16);
    held.pop();
    assert!(open(&cap, LOCAL, 67, &register).is_err());
    assert!(open(&cap, LOCAL, 68, &join).is_ok());
    drop(held);
    assert_eq!(cap.state.lock().unwrap().public, Usage::default());
}

#[test]
fn matching_resume_can_replace_a_full_sender_without_borrowing_a_receiver() {
    let fixture = Fixture::new();
    let register = fixture.bytes("registerInitB64");
    let resume = fixture.bytes("resumeInitB64");
    for original_closes_first in [true, false] {
        let cap = capacity(1);
        let original = open(&cap, LOCAL, 1, &register).unwrap();
        assert!(open(&cap, OTHER, 2, &resume).is_err());
        let lower_priority = cap
            .accept(
                LOCAL,
                connection(8),
                UnixMillis(0),
                AdmissionPriority::Anonymous,
            )
            .unwrap();
        assert!(lower_priority.inspect(&resume).is_err());
        drop(lower_priority);
        let replacement = open(&cap, LOCAL, 3, &resume).unwrap();
        assert!(open(&cap, LOCAL, 4, &resume).is_err());
        assert_eq!(cap.snapshot().controls.in_use, 1);
        let receiver = open(&cap, LOCAL, 5, &fixture.bytes("joinB64")).unwrap();
        let (first, last) = if original_closes_first {
            (original, replacement)
        } else {
            (replacement, original)
        };
        drop(first);
        assert_eq!(cap.snapshot().controls.in_use, 0);
        assert_eq!(cap.snapshot().senders.in_use, 1);
        assert!(open(&cap, LOCAL, 6, &register).is_err());
        drop((last, receiver));
        assert_eq!(cap.snapshot().senders.in_use, 0);
        assert!(open(&cap, LOCAL, 7, &register).is_ok());
    }
}

#[test]
fn metrics_observe_listener_lifetime_and_priority_reserves() {
    let metrics = crate::node::Runtime::default();
    let cap = Capacity::new(
        ConnectionLimits::default(),
        CONNECTION_ATTEMPTS,
        UnixMillis(0),
    )
    .unwrap();
    metrics.metrics.observe_capacity(&cap);
    let snapshot = metrics.snapshot().connections.unwrap();
    assert_eq!(
        (
            snapshot.senders.authenticated_limit,
            snapshot.receivers.authenticated_limit,
            snapshot.controls.authenticated_limit
        ),
        (448, 224, 28)
    );
    drop(cap);
    assert!(metrics.snapshot().connections.is_none());
}
