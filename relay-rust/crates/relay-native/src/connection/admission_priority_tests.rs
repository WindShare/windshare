use super::*;
use crate::test_support::{Fixture, connection};
use std::time::Duration;
use windshare_relay_core::registration::RegisterInit;

#[test]
fn anonymous_pressure_preserves_standard_then_owner_control_and_role_capacity() {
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
        let connect = |tier, id| -> Result<Arc<Admission>, Refusal> {
            let slot = capacity.accept(
                "192.0.2.1".parse().unwrap(),
                share,
                connection(id),
                UnixMillis(0),
                tier,
            )?;
            if let Some(request) = request {
                slot.promote_role(request, tier)?;
            }
            Ok(slot)
        };
        let mut held = Vec::new();
        for (tier, count) in [
            (CapacityTier::Anonymous, 24),
            (CapacityTier::Standard, 4),
            (CapacityTier::Owner, 4),
        ] {
            for _ in 0..count {
                held.push(connect(tier, u64::try_from(held.len() + 1).unwrap()).unwrap());
            }
            assert!(
                connect(tier, 100).is_err(),
                "tier={tier:?} request={request:?}"
            );
        }
        drop(held);
        assert!(connect(CapacityTier::Anonymous, 101).is_ok());
    }
}

#[test]
fn anonymous_attempt_churn_preserves_standard_then_owner_upgrade_rate() {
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
    let mut churn = |tier, now| -> Result<(), Refusal> {
        let id = next_id;
        next_id += 1;
        let slot = capacity.accept(
            "192.0.2.1".parse().unwrap(),
            share,
            connection(id),
            now,
            tier,
        )?;
        drop(slot);
        Ok(())
    };

    for (tier, count) in [
        (CapacityTier::Anonymous, 24),
        (CapacityTier::Standard, 4),
        (CapacityTier::Owner, 4),
    ] {
        for _ in 0..count {
            assert!(churn(tier, UnixMillis(0)).is_ok(), "tier={tier:?}");
        }
        assert_eq!(
            churn(tier, UnixMillis(0)),
            Err(Refusal::AttemptRate),
            "tier={tier:?}"
        );
    }

    // Reading the retry hint must neither manufacture nor consume a token.
    let source = "192.0.2.1".parse().unwrap();
    assert!(!capacity.owner_reserve_available(source, UnixMillis(0)));
    assert!(capacity.owner_reserve_available(source, UnixMillis(100)));

    // Under sustained anonymous pressure, single refills stay exclusively with Owner.
    assert_eq!(
        churn(CapacityTier::Anonymous, UnixMillis(100)),
        Err(Refusal::AttemptRate)
    );
    assert_eq!(
        churn(CapacityTier::Standard, UnixMillis(100)),
        Err(Refusal::AttemptRate)
    );
    assert!(churn(CapacityTier::Owner, UnixMillis(100)).is_ok());

    // Once Owner stops consuming, refills unlock Standard before Anonymous.
    assert_eq!(
        churn(CapacityTier::Anonymous, UnixMillis(600)),
        Err(Refusal::AttemptRate)
    );
    assert!(churn(CapacityTier::Standard, UnixMillis(600)).is_ok());

    // After full headroom recovers, Anonymous is admitted again.
    assert!(churn(CapacityTier::Anonymous, UnixMillis(1_100)).is_ok());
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
    let open = |id, tier| -> Result<_, Refusal> {
        let a = capacity.accept(
            [1, 1, 1, 1].into(),
            share,
            connection(id),
            UnixMillis(0),
            tier,
        )?;
        a.promote_role(fresh, tier)?;
        Ok(a)
    };
    let first = open(1, CapacityTier::Anonymous).unwrap();
    let second = open(2, CapacityTier::Standard).unwrap();
    limit(2);
    first.promote_role(fresh, CapacityTier::Anonymous).unwrap();
    assert!(matches!(
        open(3, CapacityTier::Anonymous),
        Err(Refusal::PublicCeiling(ConnectionRole::Sender))
    ));
    let owner = open(4, CapacityTier::Owner).unwrap();
    drop(first);
    assert!(matches!(
        open(5, CapacityTier::Anonymous),
        Err(Refusal::PublicCeiling(ConnectionRole::Sender))
    ));
    drop(second);
    assert!(open(6, CapacityTier::Anonymous).is_ok());
    drop(owner);
}

#[test]
fn release_uses_the_priority_charged_at_role_admission() {
    use CapacityTier::{Owner, Standard};
    let fixture = Fixture::new();
    let share = fixture.identity().share;
    let init = RegisterInit::decode(&fixture.bytes("registerInitB64")).unwrap();
    let capacity = Capacity::new(
        ConnectionLimits::default(),
        crate::config::CONNECTION_ATTEMPTS,
        UnixMillis(0),
    )
    .unwrap();

    for (control, role) in [(Standard, Owner), (Owner, Standard)] {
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
            assert_eq!(lease.tier(), role);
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
