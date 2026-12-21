use super::{AdmissionPriority::Authenticated, *};
use crate::test_support::{Fixture, connection};
use std::time::Duration;
use windshare_relay_core::registration::RegisterInit;

const SOURCE_A: IpAddr = IpAddr::V4(std::net::Ipv4Addr::new(192, 0, 2, 1));
const SOURCE_B: IpAddr = IpAddr::V6(std::net::Ipv6Addr::LOCALHOST);

fn capacity() -> Arc<Capacity> {
    Capacity::new(
        ConnectionLimits {
            senders: 2,
            receivers: 2,
            controls: 2,
            senders_per_source: 1,
            receivers_per_source: 1,
            controls_per_source: 1,
        },
        AttemptRate {
            burst: 8,
            refill: Duration::from_millis(100),
        },
        UnixMillis(0),
    )
    .unwrap()
}

fn fixture_share() -> ShareId {
    Fixture::new().identity().share
}

fn fixture_init(fixture: &Fixture) -> RegisterInit {
    RegisterInit::decode(&fixture.bytes("registerInitB64")).unwrap()
}

fn fresh(init: &RegisterInit) -> RoleRequest<'_> {
    RoleRequest::Sender {
        mode: RegistrationMode::Fresh,
        registration: init.registration(),
    }
}

#[test]
fn full_sender_capacity_preserves_bounded_stop_ingress() {
    let fixture = Fixture::new();
    let init = fixture_init(&fixture);
    let share = fixture.identity().share;
    let capacity = capacity();
    let first = capacity
        .accept(
            SOURCE_A,
            share,
            connection(1),
            UnixMillis(0),
            crate::connection::AdmissionPriority::Authenticated,
        )
        .unwrap();
    let second = capacity
        .accept(
            SOURCE_B,
            share,
            connection(2),
            UnixMillis(0),
            crate::connection::AdmissionPriority::Authenticated,
        )
        .unwrap();
    first.promote_role(fresh(&init), Authenticated).unwrap();
    second.promote_role(fresh(&init), Authenticated).unwrap();
    assert_eq!(
        capacity.state.lock().unwrap().total,
        Usage {
            senders: 2,
            receivers: 0,
            controls: 0
        }
    );
    let stop = capacity
        .accept(
            SOURCE_A,
            share,
            connection(3),
            UnixMillis(0),
            crate::connection::AdmissionPriority::Authenticated,
        )
        .unwrap();
    let competing = capacity
        .accept(
            SOURCE_B,
            share,
            connection(4),
            UnixMillis(0),
            crate::connection::AdmissionPriority::Authenticated,
        )
        .unwrap();
    assert_eq!(
        competing.promote_role(fresh(&init), Authenticated),
        Err(Refusal::Global(Pool::Sender)),
    );
    let other = "192.0.2.2".parse().unwrap();
    assert!(matches!(
        capacity.accept(
            other,
            share,
            connection(5),
            UnixMillis(0),
            crate::connection::AdmissionPriority::Authenticated
        ),
        Err(Refusal::Global(Pool::Control))
    ));
    assert!(!capacity.state.lock().unwrap().sources.contains_key(&other));
    drop(competing);
    drop(stop);
    assert_eq!(
        capacity.state.lock().unwrap().total,
        Usage {
            senders: 2,
            receivers: 0,
            controls: 0
        }
    );
    drop(first);
    drop(second);
    assert!(capacity.state.lock().unwrap().sources.is_empty());
}

#[test]
fn source_rejections_preserve_other_sources_and_do_not_partially_charge_budgets() {
    let fixture = Fixture::new();
    let init = fixture_init(&fixture);
    let share = fixture.identity().share;
    let capacity = capacity();
    let first = capacity
        .accept(
            SOURCE_A,
            share,
            connection(1),
            UnixMillis(0),
            crate::connection::AdmissionPriority::Authenticated,
        )
        .unwrap();
    assert!(matches!(
        capacity.accept(
            SOURCE_A,
            share,
            connection(2),
            UnixMillis(0),
            crate::connection::AdmissionPriority::Authenticated
        ),
        Err(Refusal::Source(Pool::Control))
    ));
    let second = capacity
        .accept(
            SOURCE_B,
            share,
            connection(3),
            UnixMillis(0),
            crate::connection::AdmissionPriority::Authenticated,
        )
        .unwrap();
    first.promote_role(fresh(&init), Authenticated).unwrap();
    first.promote_role(fresh(&init), Authenticated).unwrap();
    let competing = capacity
        .accept(
            SOURCE_A,
            share,
            connection(4),
            UnixMillis(0),
            crate::connection::AdmissionPriority::Authenticated,
        )
        .unwrap();
    assert_eq!(
        competing.promote_role(fresh(&init), Authenticated),
        Err(Refusal::Source(Pool::Sender))
    );
    second.promote_role(fresh(&init), Authenticated).unwrap();
    assert_eq!(
        capacity.state.lock().unwrap().total,
        Usage {
            senders: 2,
            receivers: 0,
            controls: 1
        }
    );
    drop(first);
    competing.promote_role(fresh(&init), Authenticated).unwrap();
    drop(second);
    drop(competing);
    assert_eq!(capacity.state.lock().unwrap().total, Usage::default());
    assert!(capacity.state.lock().unwrap().sources.is_empty());
    for id in 5..10 {
        drop(
            capacity
                .accept(
                    SOURCE_A,
                    share,
                    connection(id),
                    UnixMillis(0),
                    crate::connection::AdmissionPriority::Owner,
                )
                .unwrap(),
        );
    }
    assert!(matches!(
        capacity.accept(
            SOURCE_B,
            share,
            connection(10),
            UnixMillis(0),
            crate::connection::AdmissionPriority::Owner
        ),
        Err(Refusal::AttemptRate)
    ));
    assert!(capacity.state.lock().unwrap().sources.is_empty());
}

#[test]
fn socket_descendants_keep_both_budgets_until_the_last_owner_is_destroyed() {
    let fixture = Fixture::new();
    let init = fixture_init(&fixture);
    let share = fixture.identity().share;
    for business in [false, true] {
        let capacity = capacity();
        let supervisor = capacity
            .accept(
                SOURCE_A,
                share,
                connection(1),
                UnixMillis(0),
                crate::connection::AdmissionPriority::Authenticated,
            )
            .unwrap();
        if business {
            supervisor
                .promote_role(fresh(&init), Authenticated)
                .unwrap();
        }
        let writer = Arc::clone(&supervisor);
        let reader = Arc::clone(&supervisor);
        drop(supervisor);
        drop(reader);
        let expected = Usage {
            senders: usize::from(business),
            receivers: 0,
            controls: usize::from(!business),
        };
        assert_eq!(capacity.state.lock().unwrap().total, expected);
        assert_eq!(capacity.state.lock().unwrap().sources[&SOURCE_A], expected);
        drop(writer);
        assert_eq!(capacity.state.lock().unwrap().total, Usage::default());
        assert!(capacity.state.lock().unwrap().sources.is_empty());
        let replacement = capacity
            .accept(
                SOURCE_A,
                share,
                connection(2),
                UnixMillis(0),
                crate::connection::AdmissionPriority::Authenticated,
            )
            .unwrap();
        replacement
            .promote_role(fresh(&init), Authenticated)
            .unwrap();
    }
}

#[test]
fn closing_does_not_refund_the_attempt_rate() {
    let share = fixture_share();
    let capacity = capacity();
    for id in 1..=8 {
        drop(
            capacity
                .accept(
                    SOURCE_A,
                    share,
                    connection(id),
                    UnixMillis(0),
                    crate::connection::AdmissionPriority::Owner,
                )
                .unwrap(),
        );
    }
    assert!(matches!(
        capacity.accept(
            SOURCE_B,
            share,
            connection(9),
            UnixMillis(0),
            crate::connection::AdmissionPriority::Owner
        ),
        Err(Refusal::AttemptRate)
    ));
    assert!(matches!(
        capacity.accept(
            SOURCE_B,
            share,
            connection(10),
            UnixMillis(99),
            crate::connection::AdmissionPriority::Owner
        ),
        Err(Refusal::AttemptRate)
    ));
    assert_eq!(capacity.state.lock().unwrap().total, Usage::default());
    assert!(capacity.state.lock().unwrap().sources.is_empty());
    assert!(
        capacity
            .accept(
                SOURCE_B,
                share,
                connection(11),
                UnixMillis(100),
                crate::connection::AdmissionPriority::Owner
            )
            .is_ok()
    );
}

#[test]
fn mapped_ipv4_cannot_create_a_second_source_budget() {
    let share = fixture_share();
    let capacity = capacity();
    let _first = capacity
        .accept(
            SOURCE_A,
            share,
            connection(1),
            UnixMillis(0),
            crate::connection::AdmissionPriority::Authenticated,
        )
        .unwrap();
    assert!(matches!(
        capacity.accept(
            "::ffff:192.0.2.1".parse().unwrap(),
            share,
            connection(2),
            UnixMillis(0),
            crate::connection::AdmissionPriority::Authenticated
        ),
        Err(Refusal::Source(Pool::Control))
    ));
    assert_eq!(capacity.state.lock().unwrap().sources.len(), 1);
}
