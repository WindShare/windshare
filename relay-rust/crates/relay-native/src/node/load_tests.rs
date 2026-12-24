use super::*;
use crate::{
    config::CONNECTION_ATTEMPTS,
    connection::{Capacity, CapacityTier, ConnectionLimits, Refusal},
    node::{Settings, access::Policy},
    storage::Persistence,
    test_support::{Fixture, LOCAL_SOURCE, capture_events, connection},
};
use std::time::Duration;
use tokio::time::advance;
use windshare_relay_access::Attribution;
use windshare_relay_core::{
    clock::UnixMillis,
    identifiers::ShareId,
    registration::{RegisterInit, RegistrationMode},
    share::RoleRequest,
};

fn load_fields(node: &Runtime) -> serde_json::Value {
    let events = capture_events(|| node.log_load_summary());
    let fields = &events[0]["fields"];
    assert_eq!(fields["event"], "node_load_summary");
    fields.clone()
}

#[test]
fn resident_slot_survives_grace_and_actor_replacement_until_stop() {
    let fixture = Fixture::new();
    let identity = fixture.identity();
    let share = identity.share;
    let directory = tempfile::tempdir().unwrap();
    let store = Database::open(&directory.path().join("load.sqlite"), identity.relay).unwrap();
    let node = Runtime::new(Settings::default(), store.clone()).unwrap();
    let pending = node
        .access
        .reserve(share, Attribution::Anonymous, LOCAL_SOURCE)
        .unwrap();
    let reserved = load_fields(&node);
    assert_eq!(reserved["resident_shares"], 1);
    assert_eq!(reserved["published_registrations"], 0);

    let work = fixture.works();
    store.execute(share, &work[0]).unwrap();
    let routes = node.metrics.registrations();
    routes.publish(share);
    assert_eq!(load_fields(&node)["resident_shares"], 1);
    routes.suspend(share);
    let grace = load_fields(&node);
    assert_eq!(grace["published_registrations"], 0);
    assert_eq!(grace["idle_registrations"], 0);
    assert_eq!(grace["resident_anonymous"], 1);
    drop(pending);
    assert_eq!(load_fields(&node)["resident_shares"], 1);

    let restored = node.access.restore(share, Attribution::Anonymous).unwrap();
    routes.publish(share);
    let resumed = load_fields(&node);
    assert_eq!(resumed["published_registrations"], 1);
    assert_eq!(resumed["resident_shares"], 1);
    for operation in &work[1..] {
        store.execute(share, operation).unwrap();
    }
    routes.remove(share);
    drop(restored);
    assert_eq!(load_fields(&node)["resident_shares"], 0);
}

#[test]
fn resident_counts_follow_current_owner_policy_and_count_shares_across_issuers() {
    let node = Runtime::default();
    let mut policy = Policy {
        max_resident_shares: 18,
        owner_reserved_shares: 2,
        owner_principals: vec![[1; 16]],
        ..Policy::default()
    };
    node.access.configure(policy.clone()).unwrap();
    let restore = |id, attribution| {
        node.access
            .restore(ShareId::new([id; 12]).unwrap(), attribution)
            .unwrap()
    };
    let credential = |id| Attribution::Credential {
        principal: [id; 16],
        credential: [id; 16],
    };
    let account = |issuer| Attribution::Account {
        issuer: [issuer; 32],
        account: [1; 16],
        credential: [1; 16],
    };
    let _leases = [
        restore(1, credential(1)),
        restore(2, credential(2)),
        restore(3, credential(2)),
        restore(4, account(1)),
        restore(5, account(1)),
        restore(6, account(2)),
        restore(7, Attribution::Anonymous),
        restore(7, Attribution::Anonymous),
    ];
    let fields = load_fields(&node);
    assert_eq!(fields["resident_limit"], 18);
    assert_eq!(fields["resident_standard_limit"], 16);
    assert_eq!(fields["resident_anonymous_limit"], 14);
    assert_eq!(fields["resident_shares"], 7);
    assert_eq!(fields["resident_owner"], 1);
    assert_eq!(fields["resident_credential"], 2);
    assert_eq!(fields["resident_account"], 3);
    assert_eq!(fields["resident_anonymous"], 1);
    assert_eq!(fields["resident_public"], 6);

    policy.max_resident_shares = 5;
    policy.owner_principals = vec![[2; 16]];
    node.access.configure(policy).unwrap();
    let reduced = load_fields(&node);
    assert_eq!(reduced["resident_limit"], 5);
    assert_eq!(reduced["resident_shares"], 7);
    assert_eq!(reduced["resident_owner"], 2);
    assert_eq!(reduced["resident_credential"], 1);
    assert_eq!(reduced["resident_public"], 5);
}

#[test]
fn pool_observations_distinguish_missing_capacity_from_receiver_pressure() {
    let node = Runtime::default();
    assert!(load_fields(&node).get("sender_connections").is_none());
    let capacity = Capacity::new(
        ConnectionLimits::default(),
        CONNECTION_ATTEMPTS,
        UnixMillis(0),
    )
    .unwrap();
    assert!(capacity.access.set(node.access.clone()).is_ok());
    node.metrics.observe_capacity(&capacity);
    let unlimited = load_fields(&node);
    assert_eq!(unlimited["sender_connections"], 0);
    assert!(unlimited.get("public_connection_limit").is_none());
    node.access
        .configure(Policy {
            public_connections: 4,
            ..Policy::default()
        })
        .unwrap();

    let init = RegisterInit::decode(&Fixture::new().bytes("registerInitB64")).unwrap();
    let registration = init.registration();
    let tier = CapacityTier::Standard;
    let accept = |id| {
        capacity
            .accept(
                LOCAL_SOURCE,
                registration.route().share_id(),
                connection(id),
                UnixMillis(0),
                tier,
            )
            .unwrap()
    };
    let sender = accept(1);
    sender
        .promote_role(
            RoleRequest::Sender {
                mode: RegistrationMode::Fresh,
                registration,
            },
            tier,
        )
        .unwrap();
    let initial = load_fields(&node);
    assert_eq!(initial["public_sender_threshold"], 3);
    let _receivers = [2, 3, 4].map(|id| {
        let receiver = accept(id);
        receiver.promote_role(RoleRequest::Receiver, tier).unwrap();
        receiver
    });
    let control = accept(5);
    assert_eq!(
        control.promote_role(RoleRequest::Receiver, tier),
        Err(Refusal::PublicCeiling)
    );
    let fields = load_fields(&node);
    assert_eq!(fields["sender_connections"], 1);
    assert_eq!(fields["receiver_connections"], 3);
    assert_eq!(fields["control_connections"], 1);
    assert_eq!(fields["sender_limit"], 512);
    assert_eq!(fields["sender_standard_limit"], 448);
    assert_eq!(fields["sender_anonymous_limit"], 384);
    assert_eq!(fields["public_connection_limit"], 4);
    assert_eq!(fields["public_sender_limit"], 3);
    assert_eq!(fields["public_sender_threshold"], 1);
    assert_eq!(fields["public_senders"], 1);
    assert_eq!(fields["public_receivers"], 3);
    assert_eq!(fields["public_connection_refusals_total"], 1);
    assert_eq!(fields["receiver_refusals_total"], 0);
    assert_eq!(fields["attempt_rate_refusals_total"], 0);
}

#[tokio::test(start_paused = true)]
async fn load_log_includes_exact_minute_cutoffs_for_first_and_repeat_visits() {
    let node = Runtime::default();
    let registrations = node.metrics.registrations();
    let share = ShareId::new([1; 12]).unwrap();
    let tick = Duration::from_millis(1);
    registrations.publish(share);
    advance(Duration::from_mins(6).checked_sub(tick).unwrap()).await;
    let early = load_fields(&node);
    assert_eq!(early["idle_registrations"], 1);
    assert_eq!(early["idle_registrations_ge_6m"], 0);
    advance(tick).await;
    let six = load_fields(&node);
    assert_eq!(six["idle_registrations_ge_6m"], 1);
    assert_eq!(six["idle_registrations_ge_10m"], 0);
    registrations.activate(share);
    registrations.last_session_ended(share);

    advance(Duration::from_mins(10).checked_sub(tick).unwrap()).await;
    assert_eq!(load_fields(&node)["idle_registrations_ge_10m"], 0);
    advance(tick).await;
    let ten = load_fields(&node);
    assert_eq!(ten["idle_registrations_ge_6m"], 1);
    assert_eq!(ten["idle_registrations_ge_10m"], 1);
    assert_eq!(ten["idle_registrations_ge_1h"], 0);
    registrations.activate(share);

    // Distinct counts make a swapped or duplicated log field observable.
    registrations.last_session_ended(share);
    advance(Duration::from_mins(6)).await;
    registrations.activate(share);
    registrations.last_session_ended(share);
    registrations.activate(share);
    let active = load_fields(&node);
    assert_eq!(active["idle_registrations"], 0);
    assert_eq!(active["first_activations_total"], 1);
    assert_eq!(active["first_activations_after_6m_total"], 1);
    assert_eq!(active["first_activations_after_10m_total"], 0);
    assert_eq!(active["repeat_activations_total"], 3);
    assert_eq!(active["repeat_activations_after_6m_total"], 2);
    assert_eq!(active["repeat_activations_after_10m_total"], 1);
    assert_eq!(active["repeat_activations_after_1h_total"], 0);
}

#[tokio::test(start_paused = true)]
async fn load_log_distinguishes_live_idle_counts_from_cumulative_confirmations() {
    let node = Runtime::default();
    let registrations = node.metrics.registrations();
    let new = ShareId::new([1; 12]).unwrap();
    let returning = ShareId::new([2; 12]).unwrap();
    registrations.publish(new);
    registrations.publish(returning);
    registrations.activate(returning);
    registrations.last_session_ended(returning);

    advance(Duration::from_hours(72)).await;
    let weekend = load_fields(&node);
    assert_eq!(weekend["published_registrations"], 2);
    assert_eq!(weekend["idle_registrations_ge_72h"], 2);
    assert_eq!(weekend["idle_registrations_ge_96h"], 0);
    registrations.activate(returning);
    advance(Duration::from_hours(24)).await;
    assert_eq!(load_fields(&node)["idle_registrations_ge_96h"], 1);
    registrations.activate(new);
    registrations.remove(new);
    registrations.remove(returning);
    for _ in 0..2 {
        let after = load_fields(&node);
        assert_eq!(after["published_registrations"], 0);
        assert_eq!(after["idle_registrations_ge_1h"], 0);
        assert_eq!(after["first_activations_total"], 2);
        assert_eq!(after["first_activations_after_6m_total"], 1);
        assert_eq!(after["first_activations_after_10m_total"], 1);
        assert_eq!(after["first_activations_after_96h_total"], 1);
        assert_eq!(after["repeat_activations_total"], 1);
        assert_eq!(after["repeat_activations_after_72h_total"], 1);
        assert_eq!(after["repeat_activations_after_96h_total"], 0);
    }
}
