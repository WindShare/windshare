use super::*;
use crate::{
    config::CONNECTION_ATTEMPTS,
    connection::{AdmissionPriority, Capacity, ConnectionLimits},
    test_support::{Fixture, connection},
};
use std::net::{IpAddr, Ipv4Addr};
use windshare_relay_core::{
    clock::UnixMillis,
    registration::{RegisterInit, RegistrationMode},
    share::RoleRequest,
};

const SOURCE: IpAddr = IpAddr::V4(Ipv4Addr::LOCALHOST);

struct DestructionProbe {
    capacity: Arc<Capacity>,
    business: bool,
}

impl Drop for DestructionProbe {
    fn drop(&mut self) {
        let fixture = Fixture::new();
        let attempt = self.capacity.accept(
            SOURCE,
            fixture.identity().share,
            connection(2),
            UnixMillis(0),
            AdmissionPriority::Authenticated,
        );
        if self.business {
            let init = RegisterInit::decode(&fixture.bytes("registerInitB64")).unwrap();
            assert!(
                attempt
                    .unwrap()
                    .promote_role(
                        RoleRequest::Sender {
                            mode: RegistrationMode::Fresh,
                            registration: init.registration(),
                        },
                        AdmissionPriority::Authenticated
                    )
                    .is_err()
            );
        } else {
            assert!(attempt.is_err());
        }
    }
}

#[test]
fn unpolled_transport_retains_both_budgets_through_its_destructor() {
    for business in [false, true] {
        let capacity = Capacity::new(
            ConnectionLimits {
                senders: 1,
                receivers: 1,
                controls: 1,
                senders_per_source: 1,
                receivers_per_source: 1,
                controls_per_source: 1,
            },
            CONNECTION_ATTEMPTS,
            UnixMillis(0),
        )
        .unwrap();
        let fixture = Fixture::new();
        let init = RegisterInit::decode(&fixture.bytes("registerInitB64")).unwrap();
        let fresh = RoleRequest::Sender {
            mode: RegistrationMode::Fresh,
            registration: init.registration(),
        };
        let share = fixture.identity().share;
        let admission = capacity
            .accept(
                SOURCE,
                share,
                connection(1),
                UnixMillis(0),
                AdmissionPriority::Authenticated,
            )
            .unwrap();
        if business {
            admission
                .promote_role(fresh, AdmissionPriority::Authenticated)
                .unwrap();
        }
        let socket = AdmittedSocket::new(
            DestructionProbe {
                capacity: Arc::clone(&capacity),
                business,
            },
            admission,
        );
        drop(socket);
        let replacement = capacity
            .accept(
                SOURCE,
                share,
                connection(3),
                UnixMillis(0),
                AdmissionPriority::Authenticated,
            )
            .unwrap();
        replacement
            .promote_role(fresh, AdmissionPriority::Authenticated)
            .unwrap();
    }
}
