use super::*;
use crate::test_support::{Fixture, connection};
use std::time::Duration;
use windshare_relay_core::registration::RegisterInit;

#[test]
fn anonymous_pressure_preserves_authenticated_then_owner_control_and_role_capacity() {
    let fixture = Fixture::new();
    let init = RegisterInit::decode(&fixture.bytes("registerInitB64")).unwrap();
    let share = fixture.identity().share;
    let fresh = RoleRequest::Sender {
        mode: RegistrationMode::Fresh,
        registration: init.registration(),
    };
    for request in [None, Some(fresh), Some(RoleRequest::Receiver)] {
        let capacity = Capacity::new(
            ConnectionLimits {
                senders: 32,
                receivers: 32,
                controls: 32,
                senders_per_source: 32,
                receivers_per_source: 32,
                controls_per_source: 32,
            },
            AttemptRate {
                burst: 128,
                refill: Duration::from_secs(1),
            },
            UnixMillis(0),
        )
        .unwrap();
        let connect = |priority, id| -> Result<Arc<Admission>, Refusal> {
            let slot = capacity.accept(
                "192.0.2.1".parse().unwrap(),
                share,
                connection(id),
                UnixMillis(0),
                priority,
            )?;
            if let Some(request) = request {
                slot.promote_role(request, priority)?;
            }
            Ok(slot)
        };
        let mut held = Vec::new();
        for (priority, count) in [
            (AdmissionPriority::Anonymous, 24),
            (AdmissionPriority::Authenticated, 4),
            (AdmissionPriority::Owner, 4),
        ] {
            for _ in 0..count {
                held.push(connect(priority, u64::try_from(held.len() + 1).unwrap()).unwrap());
            }
            assert!(
                connect(priority, 100).is_err(),
                "priority={priority:?} request={request:?}"
            );
        }
        drop(held);
        assert!(connect(AdmissionPriority::Anonymous, 101).is_ok());
    }
}

#[test]
fn anonymous_attempt_churn_preserves_authenticated_then_owner_upgrade_rate() {
    let share = Fixture::new().identity().share;
    let capacity = Capacity::new(
        ConnectionLimits {
            senders: 32,
            receivers: 32,
            controls: 32,
            senders_per_source: 32,
            receivers_per_source: 32,
            controls_per_source: 32,
        },
        AttemptRate {
            burst: 32,
            refill: Duration::from_millis(100),
        },
        UnixMillis(0),
    )
    .unwrap();
    let mut next_id = 1u64;
    let mut churn = |priority, now| -> Result<(), Refusal> {
        let id = next_id;
        next_id += 1;
        let slot = capacity.accept(
            "192.0.2.1".parse().unwrap(),
            share,
            connection(id),
            now,
            priority,
        )?;
        drop(slot);
        Ok(())
    };

    for (priority, count) in [
        (AdmissionPriority::Anonymous, 24),
        (AdmissionPriority::Authenticated, 4),
        (AdmissionPriority::Owner, 4),
    ] {
        for _ in 0..count {
            assert!(
                churn(priority, UnixMillis(0)).is_ok(),
                "priority={priority:?}"
            );
        }
        assert_eq!(
            churn(priority, UnixMillis(0)),
            Err(Refusal::AttemptRate),
            "priority={priority:?}"
        );
    }

    // Under sustained anonymous pressure, single refills stay exclusively with Owner.
    assert_eq!(
        churn(AdmissionPriority::Anonymous, UnixMillis(100)),
        Err(Refusal::AttemptRate)
    );
    assert_eq!(
        churn(AdmissionPriority::Authenticated, UnixMillis(100)),
        Err(Refusal::AttemptRate)
    );
    assert!(churn(AdmissionPriority::Owner, UnixMillis(100)).is_ok());

    // Once Owner stops consuming, refills unlock Authenticated before Anonymous.
    assert_eq!(
        churn(AdmissionPriority::Anonymous, UnixMillis(600)),
        Err(Refusal::AttemptRate)
    );
    assert!(churn(AdmissionPriority::Authenticated, UnixMillis(600)).is_ok());

    // After full headroom recovers, Anonymous is admitted again.
    assert!(churn(AdmissionPriority::Anonymous, UnixMillis(1_100)).is_ok());
}

#[test]
fn lowering_public_ceiling_preserves_existing_and_owner_connections() {
    use crate::node::access::{Policy, Service};
    let service = Service::default();
    let limit = |n| {
        service
            .configure(Policy {
                public_connections: n,
                ..Default::default()
            })
            .unwrap();
    };
    limit(3);
    let capacity = Capacity::new(
        ConnectionLimits::default(),
        AttemptRate {
            burst: 64,
            refill: Duration::from_secs(1),
        },
        UnixMillis(0),
    )
    .unwrap();
    assert!(capacity.access.set(service.clone()).is_ok());
    let fixture = Fixture::new();
    let share = fixture.identity().share;
    let init = RegisterInit::decode(&fixture.bytes("registerInitB64")).unwrap();
    let fresh = RoleRequest::Sender {
        mode: RegistrationMode::Fresh,
        registration: init.registration(),
    };
    let open = |id, priority| -> Result<_, Refusal> {
        let a = capacity.accept(
            [1, 1, 1, 1].into(),
            share,
            connection(id),
            UnixMillis(0),
            priority,
        )?;
        a.promote_role(fresh, priority)?;
        Ok(a)
    };
    let first = open(1, AdmissionPriority::Anonymous).unwrap();
    let second = open(2, AdmissionPriority::Authenticated).unwrap();
    limit(2);
    first
        .promote_role(fresh, AdmissionPriority::Anonymous)
        .unwrap();
    assert!(matches!(
        open(3, AdmissionPriority::Anonymous),
        Err(Refusal::PublicCeiling)
    ));
    let owner = open(4, AdmissionPriority::Owner).unwrap();
    drop(first);
    assert!(matches!(
        open(5, AdmissionPriority::Anonymous),
        Err(Refusal::PublicCeiling)
    ));
    drop(second);
    assert!(open(6, AdmissionPriority::Anonymous).is_ok());
    drop(owner);
}

#[test]
fn release_uses_the_priority_charged_at_role_admission() {
    use AdmissionPriority::{Authenticated, Owner};
    let fixture = Fixture::new();
    let share = fixture.identity().share;
    let init = RegisterInit::decode(&fixture.bytes("registerInitB64")).unwrap();
    let capacity = Capacity::new(
        ConnectionLimits::default(),
        crate::config::CONNECTION_ATTEMPTS,
        UnixMillis(0),
    )
    .unwrap();

    for (control, role) in [(Authenticated, Owner), (Owner, Authenticated)] {
        for request in [
            RoleRequest::Sender {
                mode: RegistrationMode::Fresh,
                registration: init.registration(),
            },
            RoleRequest::Receiver,
        ] {
            let lease = capacity
                .accept(
                    std::net::Ipv4Addr::LOCALHOST.into(),
                    share,
                    connection(1),
                    UnixMillis(0),
                    control,
                )
                .unwrap();
            lease.promote_role(request, role).unwrap();
            assert_eq!(lease.priority(), role);
            let expected = match request {
                RoleRequest::Sender { .. } => Pool::Sender,
                RoleRequest::Receiver => Pool::Receiver,
            };
            assert_eq!(
                capacity.state.lock().unwrap().public[expected],
                usize::from(role != Owner)
            );
            drop(lease);
            let state = capacity.state.lock().unwrap();
            assert_eq!(state.public, Usage::default());
            assert_eq!(state.total, Usage::default());
            assert!(state.sources.is_empty());
            drop(state);
        }
    }
}
