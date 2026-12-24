use super::*;
use crate::{
    node::{Settings, access::Policy},
    storage::Persistence,
};
use windshare_relay_core::lifecycle::Record;

fn settings(limit: usize) -> Settings {
    Settings {
        access: Policy {
            max_resident_shares: limit,
            owner_reserved_shares: 0,
            shares_per_principal: limit,
            ..guest_policy()
        },
        ..Settings::default()
    }
}

fn open(path: &Path, endpoint: Endpoint) -> ServerSetup {
    Server::open(
        endpoint,
        OriginPolicy::default(),
        SourcePolicy::default(),
        ConnectionLimits::default(),
        path,
    )
    .unwrap()
}

async fn stop_and_drain(registry: &Arc<Registry>, share: &SignedShare, id: u64) {
    let (handle, _writer) = stop_share(registry, share, id, [9; 16]).await;
    let generation = handle.generation.clone();
    let (receipt, applied) = oneshot::channel();
    handle
        .tx
        .send(Event::Closed(reference(id), receipt))
        .await
        .unwrap();
    applied.await.unwrap();
    drop(handle);
    timeout(TEST_BUDGET, generation.wait_released())
        .await
        .unwrap();
    assert!(matches!(
        registry
            .store
            .load(share.share_id)
            .unwrap()
            .unwrap()
            .record(),
        Record::Stopped(_)
    ));
}

#[tokio::test]
async fn downsized_restart_preserves_existing_shares_until_they_drain() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("restart.sqlite");
    let endpoint = Endpoint::parse("ws://localhost:8787/v2/ws").unwrap();
    let [first, second, next] = [11, 22, 33].map(|seed| SignedShare::new(seed, endpoint.identity));
    {
        let registry = open(&path, endpoint.clone())
            .configure(settings(2), None)
            .unwrap()
            .registry;
        let _first = publish_share(&registry, &first, 1, GUEST_SECRET).await;
        let _second = publish_share(&registry, &second, 2, GUEST_SECRET).await;
        registry.shutdown().await.unwrap();
        drop(registry);
    }

    let setup = open(&path, endpoint);
    assert!(setup.registry.actors.lock().unwrap().is_empty());
    let registry = setup.configure(settings(1), None).unwrap().registry;
    // No yield: the very first ingress decision must already see both owners.
    assert_eq!(registry.actors.lock().unwrap().len(), 2);
    for share in [&first, &second] {
        assert_eq!(
            registry.node.access.control_tier(share.share_id, None, 0),
            Standard
        );
        let _existing = registry
            .attach(share.share_id, CapacityTier::Anonymous)
            .unwrap();
    }
    assert!(registry.attach(next.share_id, CapacityTier::Owner).is_err());
    let failed = registry.attach(first.share_id, Standard).unwrap();
    failed.task.abort();
    timeout(TEST_BUDGET, failed.generation.wait_released())
        .await
        .unwrap();
    drop(failed);
    // Recovery keeps the original slot above the new limit, even if another
    // share arrives before the sender reconnects.
    assert!(registry.attach(next.share_id, Standard).is_err());
    stop_and_drain(&registry, &first, 3).await;
    assert!(registry.attach(first.share_id, Standard).is_err());
    assert!(registry.attach(next.share_id, Standard).is_err());
    stop_and_drain(&registry, &second, 4).await;
    let _published = publish_share(&registry, &next, 5, GUEST_SECRET).await;
    registry.shutdown().await.unwrap();
    drop(registry);
}

#[tokio::test]
async fn failed_publisher_keeps_its_slot_until_grace_expires_without_ingress() {
    use windshare_relay_core::lifecycle::SENDER_GRACE;

    for initial in [1, 2] {
        let directory = tempfile::tempdir().unwrap();
        let endpoint = Endpoint::parse("ws://localhost:8787/v2/ws").unwrap();
        let [first, next] = [11, 22].map(|seed| SignedShare::new(seed, endpoint.identity));
        let registry = open(&directory.path().join("failed.sqlite"), endpoint)
            .configure(settings(initial), None)
            .unwrap()
            .registry;
        let (failed, _writer) = publish_share(&registry, &first, 1, GUEST_SECRET).await;
        if initial > 1 {
            registry
                .node
                .update(settings(1), crate::node::now())
                .unwrap();
        }
        failed.task.abort();
        timeout(TEST_BUDGET, failed.generation.wait_released())
            .await
            .unwrap();
        assert!(registry.attach(next.share_id, Standard).is_err());
        let replacement = registry.actors.lock().unwrap()[&first.share_id]
            .generation
            .clone();
        assert_ne!(replacement.identity(), failed.generation.identity());
        timeout(TEST_BUDGET, async {
            while !matches!(
                registry
                    .store
                    .load(first.share_id)
                    .unwrap()
                    .unwrap()
                    .record(),
                Record::Grace(_)
            ) {
                tokio::task::yield_now().await;
            }
        })
        .await
        .unwrap();

        // Leave the failed handle alive: stale attachments cannot extend a lease.
        tokio::time::pause();
        tokio::time::advance(SENDER_GRACE).await;
        tokio::time::resume();
        timeout(TEST_BUDGET, replacement.wait_released())
            .await
            .unwrap();
        assert!(registry.store.load(first.share_id).unwrap().is_none());
        let _published = publish_share(&registry, &next, 2, GUEST_SECRET).await;
        registry.shutdown().await.unwrap();
        drop(registry);
    }
}

#[tokio::test]
async fn principal_charge_survives_cleanup_and_rebuild_with_an_already_queued_share() {
    use windshare_relay_core::{access::RegistrationDecision, error_frame::ErrorFrame};

    let RegistrationDecision::Unavailable(retry) = RegistrationDecision::SERVICE_UNAVAILABLE else {
        unreachable!()
    };
    let refusal = ErrorFrame::AccessUnavailable(retry).encode();
    let directory = tempfile::tempdir().unwrap();
    let (registry, secret) =
        registry_with_single_share_quota(&directory.path().join("quota.sqlite"));
    let [first, next] = [11, 22].map(|seed| SignedShare::new(seed, registry.endpoint.identity));
    let (failed, _sender) = publish_share(&registry, &first, 1, secret).await;
    let (queued, mut writer) = connect_share(&registry, next.share_id, 2, Some(secret)).await;
    let (release, pending) = oneshot::channel::<()>();
    let child = tokio::spawn(failed.generation.track(pending));
    failed.task.abort();
    timeout(TEST_BUDGET, failed.generation.cancelled())
        .await
        .unwrap();
    queued
        .tx
        .send(Event::Control(reference(2), next.register_init()))
        .await
        .unwrap();
    assert_eq!(read_frame(&mut writer).await, refusal);
    release.send(()).unwrap();
    child.await.unwrap().unwrap();
    timeout(TEST_BUDGET, failed.generation.wait_released())
        .await
        .unwrap();
    assert_eq!(
        registry.node.access.control_tier(first.share_id, None, 0),
        Standard
    );
    let (again, mut writer) = connect_share(&registry, next.share_id, 3, Some(secret)).await;
    again
        .tx
        .send(Event::Control(reference(3), next.register_init()))
        .await
        .unwrap();
    assert_eq!(read_frame(&mut writer).await, refusal);
    stop_and_drain(&registry, &first, 4).await;
    let _published = publish_share(&registry, &next, 5, secret).await;
    registry.shutdown().await.unwrap();
}

#[tokio::test]
async fn anonymous_source_survives_a_local_rebuild_but_not_an_abandoned_reservation() {
    use crate::{node::access::RefusalReason, test_support::LOCAL_SOURCE};
    use windshare_relay_core::access::Attribution;

    let directory = tempfile::tempdir().unwrap();
    let endpoint = Endpoint::parse("ws://localhost:8787/v2/ws").unwrap();
    let [share, next] = [11, 22].map(|seed| SignedShare::new(seed, endpoint.identity));
    let mut config = settings(4);
    config.access.anonymous = true;
    let registry = open(&directory.path().join("authority.sqlite"), endpoint)
        .configure(config, None)
        .unwrap()
        .registry;
    let probe = || {
        registry
            .node
            .access
            .reserve(next.share_id, Attribution::Anonymous, LOCAL_SOURCE)
            .map_err(|refusal| refusal.reason)
    };

    let (pending, mut writer) = connect_share(&registry, share.share_id, 1, None).await;
    pending
        .tx
        .send(Event::Control(reference(1), share.register_init()))
        .await
        .unwrap();
    assert_eq!(&read_frame(&mut writer).await[..4], b"WS2Q");
    pending.task.abort();
    timeout(TEST_BUDGET, pending.generation.wait_released())
        .await
        .unwrap();
    drop(probe().unwrap());

    let (published, _writer) = publish_share(&registry, &share, 2, None).await;
    published.task.abort();
    timeout(TEST_BUDGET, published.generation.wait_released())
        .await
        .unwrap();
    assert!(matches!(
        probe(),
        Err(RefusalReason::AnonymousSourceShareLimit)
    ));
    stop_and_drain(&registry, &share, 3).await;
    drop(probe().unwrap());
    registry.shutdown().await.unwrap();
    drop(registry);
}

#[tokio::test]
async fn reload_changes_new_admission_without_evicting_existing_sockets() {
    let (directory, initial, fixture) = registry();
    let endpoint = initial.endpoint.clone();
    drop(initial);
    let registry = open(&directory.path().join("authority.sqlite"), endpoint)
        .configure(settings(2), None)
        .unwrap()
        .registry;
    let share = fixture.identity().share;
    let other = ShareId::new([2; 12]).unwrap();
    let existing = registry.attach(share, Standard).unwrap();
    registry
        .node
        .update(settings(1), crate::node::now())
        .unwrap();
    let repeated = registry.attach(share, Standard).unwrap();
    assert_eq!(
        existing.generation.identity(),
        repeated.generation.identity()
    );
    assert!(registry.attach(other, Standard).is_err());
    assert_eq!(registry.node.snapshot().share_actor_refusals, 1);
    registry
        .node
        .update(settings(2), crate::node::now())
        .unwrap();
    let _new = registry.attach(other, Standard).unwrap();
    assert_eq!(registry.node.snapshot().share_actor_refusals, 1);
    registry.shutdown().await.unwrap();
    drop(registry);
}

#[tokio::test]
async fn expired_grace_drains_on_restart_without_an_incoming_connection() {
    use crate::{config::limits, environment::Trace, test_support::work};
    use windshare_relay_core::share::ShareRelay;

    let (directory, initial, fixture) = registry();
    let share = fixture.identity().share;
    let published = initial
        .store
        .execute(share, &fixture.works()[0])
        .unwrap()
        .unwrap();
    // Simulate an earlier host losing its sender. Its persisted grace deadline
    // must not gain another window just because the node restarts.
    let (_, detached) = ShareRelay::restore(
        fixture.identity(),
        limits(),
        Some(published.record()),
        Trace,
        UnixMillis(0),
    )
    .unwrap();
    let grace = initial
        .store
        .execute(share, &work(detached).operation)
        .unwrap()
        .unwrap();
    assert!(matches!(grace.record(), Record::Grace(_)));
    let endpoint = initial.endpoint.clone();
    drop(initial);

    let registry = open(&directory.path().join("authority.sqlite"), endpoint)
        .configure(settings(1), None)
        .unwrap()
        .registry;
    let generation = registry.actors.lock().unwrap()[&share].generation.clone();
    timeout(TEST_BUDGET, generation.wait_released())
        .await
        .unwrap();
    assert!(registry.store.load(share).unwrap().is_none());
    let _new = registry
        .attach(ShareId::new([2; 12]).unwrap(), Standard)
        .unwrap();
    registry.shutdown().await.unwrap();
    drop(registry);
}

#[tokio::test]
async fn startup_finishes_pending_stop_without_waiting_for_a_socket() {
    let (directory, registry, fixture) = registry();
    let share = fixture.identity().share;
    for operation in &fixture.works()[..2] {
        registry.store.execute(share, operation).unwrap();
    }
    let endpoint = registry.endpoint.clone();
    drop(registry);
    let path = directory.path().join("authority.sqlite");
    let registry = open(&path, endpoint)
        .configure(settings(1), None)
        .unwrap()
        .registry;
    let generation = registry.actors.lock().unwrap()[&share].generation.clone();
    timeout(TEST_BUDGET, generation.wait_released())
        .await
        .unwrap();
    assert!(registry.store.resident_inventory().is_empty());
    assert!(matches!(
        registry.store.load(share).unwrap().unwrap().record(),
        Record::Stopped(_)
    ));
    registry.shutdown().await.unwrap();
    drop(registry);
}

#[tokio::test]
async fn unattached_socket_keeps_the_generation_until_the_last_lease_drops() {
    let (_directory, registry, fixture) = registry();
    let share = fixture.identity().share;
    let first = registry.attach(share, Standard).unwrap();
    let next = registry.attach(share, Standard).unwrap();
    let generation = first.generation.clone();
    drop(first);
    let (receipt, applied) = oneshot::channel();
    next.tx
        .send(Event::Closed(reference(1), receipt))
        .await
        .unwrap();
    applied.await.unwrap();
    assert!(!next.tx.is_closed());
    drop(next);
    timeout(TEST_BUDGET, generation.wait_released())
        .await
        .unwrap();
}
