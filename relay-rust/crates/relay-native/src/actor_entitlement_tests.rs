use super::*;
use windshare_relay_access::{AccountId, usage::MILLIS_PER_SECOND};
use windshare_relay_core::lifecycle::Refusal;

const NO_REQUESTS: &[AccountId] = &[];

#[tokio::test]
async fn stale_lookup_only_follows_successful_live_admission_to_the_reporting_node() {
    let fixture = Fixture::new();
    let now = fixture.now(false).0 / MILLIS_PER_SECOND;
    let (generation, ticket, policy) = access_fixture(now - ENTITLEMENT_LIFETIME);
    let node = Runtime::default();
    node.access.configure(policy).unwrap();
    node.usage.configure(generation.issuer);
    set_admission(&node, generation, 1, Admission::Accepting);
    with_sender(&node, &fixture, Some(&ticket), async |sender| {
        assert_eq!(&read(&mut sender.writer).await[..4], b"WS2Q");
    })
    .await;
    assert_eq!(node.usage.take_entitlement_requests(), NO_REQUESTS);
    assert!(
        with_sender(&node, &fixture, Some(&ticket), async |sender| {
            sender.finish_registration(&fixture).await;
        })
        .await
    );
    assert_eq!(node.usage.take_entitlement_requests(), [ACCOUNT_ID]);
    set_admission(&node, generation, 2, Admission::Disabled);
    assert!(
        !with_sender(&node, &fixture, Some(&ticket), async |sender| {
            assert_refused(&mut sender.writer, ErrorFrame::AccessDenied).await;
        })
        .await
    );
    assert_eq!(node.usage.take_entitlement_requests(), NO_REQUESTS);
}

#[tokio::test]
async fn resume_and_join_refresh_the_resident_account_only_after_admission() {
    let fixture = Fixture::new();
    // The ticket stays valid while its entitlement expires at the RESUME boundary.
    let expires = resume_now(&fixture) / MILLIS_PER_SECOND;
    let (generation, ticket, policy) = access_fixture(expires - ENTITLEMENT_LIFETIME);
    let node = Runtime::default();
    node.access.configure(policy).unwrap();
    node.usage.configure(generation.issuer);
    set_admission(&node, generation, 1, Admission::Accepting);
    let directory = tempfile::tempdir().unwrap();
    let store = Database::open(
        &directory.path().join("authority.sqlite"),
        fixture.identity().relay,
    )
    .unwrap();
    with_access_actor(node.clone(), store, &fixture, async |harness| {
        let _sender = harness.publish(1, Some(&ticket), &fixture).await;
        assert_eq!(node.usage.take_entitlement_requests(), NO_REQUESTS);
        harness
            .tx
            .send(Event::Disconnected(reference(1)))
            .await
            .unwrap();
        harness
            .now
            .store(resume_now(&fixture), std::sync::atomic::Ordering::Release);
        let mut detached = harness.send_join(2, &fixture).await;
        assert_refused(&mut detached, Refusal::SenderDetached.frame().unwrap()).await;
        assert_eq!(node.usage.take_entitlement_requests(), NO_REQUESTS);

        let mut resumed = harness.start_resume(3, None, &fixture).await;
        assert_eq!(&read(&mut resumed).await[..4], b"WS2Q");
        assert_eq!(node.usage.take_entitlement_requests(), NO_REQUESTS);
        harness.send(3, fixture.bytes("resumeProofB64")).await;
        assert_eq!(read(&mut resumed).await, fixture.bytes("registeredB64"));
        assert_eq!(node.usage.take_entitlement_requests(), [ACCOUNT_ID]);

        let mut joined = harness.send_join(4, &fixture).await;
        assert_eq!(&read(&mut joined).await[..4], b"WS2D");
        assert_eq!(node.usage.take_entitlement_requests(), [ACCOUNT_ID]);

        // Spent and stale balances have the same scheduling class.
        assert!(node.access.refresh(
            generation.issuer,
            ACCOUNT_ID,
            Entitlement {
                day: expires / DAY_SECONDS,
                version: 2,
                valid_until: expires + ENTITLEMENT_LIFETIME,
                remaining_bytes: 0,
                remaining_priority_seconds: 1,
            },
            expires,
        ));
        let mut second = harness.send_join(5, &fixture).await;
        assert_eq!(&read(&mut second).await[..4], b"WS2D");
        assert_eq!(node.usage.take_entitlement_requests(), NO_REQUESTS);
    })
    .await;
}
