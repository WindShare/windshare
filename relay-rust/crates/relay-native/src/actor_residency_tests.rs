use super::*;
use crate::node::access::RefusalReason;
use std::sync::atomic::Ordering;
use windshare_relay_core::{
    access::{Attribution, RegistrationDecision},
    identifiers::ShareId,
    lifecycle::{Refusal, SENDER_GRACE},
};

fn single_source_slot() -> Runtime {
    let node = Runtime::default();
    node.access
        .configure(Policy {
            owner_reserved_shares: crate::config::MAX_RESIDENT_SHARES - 4,
            ..Policy::default()
        })
        .unwrap();
    node
}

fn other_share(node: &Runtime) -> Result<crate::node::access::Residency, RefusalReason> {
    node.access
        .reserve(
            ShareId::new([1; 12]).unwrap(),
            Attribution::Anonymous,
            LOCAL_SOURCE,
        )
        .map_err(|refusal| refusal.reason)
}

#[tokio::test]
async fn anonymous_registration_is_retryable_and_the_charge_expires_with_grace() {
    let fixture = Fixture::new();
    let directory = tempfile::tempdir().unwrap();
    let store = Database::open(
        &directory.path().join("authority.sqlite"),
        fixture.identity().relay,
    )
    .unwrap();
    let node = single_source_slot();
    let occupied = other_share(&node).unwrap();
    with_access_actor(node.clone(), store, &fixture, async |harness| {
        let mut refused = harness.connect(1, None, &fixture).await;
        harness.send(1, fixture.bytes("registerInitB64")).await;
        let RegistrationDecision::Unavailable(retry) = RegistrationDecision::SERVICE_UNAVAILABLE
        else {
            unreachable!()
        };
        assert_refused(&mut refused, ErrorFrame::AccessUnavailable(retry)).await;
        drop(occupied);

        let _sender = harness.publish(2, None, &fixture).await;
        harness
            .tx
            .send(Event::Disconnected(reference(2)))
            .await
            .unwrap();
        let mut during_grace = harness.send_join(3, &fixture).await;
        assert_refused(&mut during_grace, Refusal::SenderDetached.frame().unwrap()).await;
        assert!(matches!(
            other_share(&node),
            Err(RefusalReason::AnonymousSourceShareLimit)
        ));

        harness.now.store(
            fixture.now(false).saturating_add(SENDER_GRACE).0,
            Ordering::Release,
        );
        let mut expired = harness.send_join(4, &fixture).await;
        assert_refused(&mut expired, ErrorFrame::NotFound).await;
        assert!(other_share(&node).is_ok());
    })
    .await;
}

#[tokio::test]
async fn restored_anonymous_share_is_charged_only_after_a_proven_resume() {
    let fixture = Fixture::new();
    let directory = tempfile::tempdir().unwrap();
    let store = Database::open(
        &directory.path().join("authority.sqlite"),
        fixture.identity().relay,
    )
    .unwrap();
    with_access_actor(
        single_source_slot(),
        store.clone(),
        &fixture,
        async |harness| {
            let _sender = harness.publish(1, None, &fixture).await;
        },
    )
    .await;

    let node = single_source_slot();
    let seeds = VecDeque::from([resume_seed(&fixture)]);
    with_access_actor_seeds(node.clone(), store, &fixture, seeds, async |harness| {
        let mut resumed = harness.start_resume(2, None, &fixture).await;
        assert_eq!(&read(&mut resumed).await[..4], b"WS2Q");
        let occupied = other_share(&node).unwrap();
        harness.send(2, fixture.bytes("resumeProofB64")).await;
        assert_eq!(read(&mut resumed).await, fixture.bytes("registeredB64"));
        drop(occupied);
        assert!(matches!(
            other_share(&node),
            Err(RefusalReason::AnonymousSourceShareLimit)
        ));
    })
    .await;
}
