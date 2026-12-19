use super::*;
use windshare_relay_access::entitlement::Class;
use windshare_relay_core::identifiers::ShareId;

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
enum Scenario {
    LostReceipt,
    Rejoin,
    ClockRollback,
    InFlight,
}

#[tokio::test]
async fn a_status_covering_a_lost_receipt_never_charges_twice() {
    exercise(Scenario::LostReceipt).await;
}

#[tokio::test]
async fn a_stopped_share_settles_without_a_resident_heartbeat() {
    exercise(Scenario::Rejoin).await;
}

#[tokio::test]
async fn overlapping_service_does_not_leave_a_phantom_debit() {
    exercise(Scenario::ClockRollback).await;
}

#[tokio::test]
async fn a_receipt_cannot_forgive_service_earned_after_flush() {
    exercise(Scenario::InFlight).await;
}

async fn exercise(scenario: Scenario) {
    let now = crate::node::now().unsigned_abs();
    let mut authority = FakeAuthority::new(now, 1_024, false);
    authority.priority_seconds = 90;
    authority.lose_receipt = scenario == Scenario::LostReceipt;
    let state = Arc::new(Mutex::new(authority));
    let (url, server) = spawn_fake_authority(Arc::clone(&state)).await;
    let dir = tempfile::tempdir().unwrap();
    let (reporter, store, attribution) =
        cycle_reporter(dir.path(), &state.lock().unwrap(), url, None);
    let Attribution::Account {
        issuer, account, ..
    } = attribution
    else {
        unreachable!()
    };
    let governor = &reporter.node.governor;
    let reserve = |id| {
        reporter
            .node
            .access
            .reserve(ShareId::new([id; 12]).unwrap(), attribution)
            .unwrap()
    };
    let mut resident = Some(reserve(7));
    reporter.refresh().await.unwrap();
    let class = || governor.test_class(attribution, now);
    assert_eq!(class(), Class::Priority);
    let midnight = now / DAY_SECONDS * DAY_MILLIS;
    let spend = |start_ms: u64, end_ms: u64| {
        governor.test_record_service(PrioritySpan {
            account,
            start_ms: midnight + start_ms,
            end_ms: midnight + end_ms,
        });
    };
    if scenario == Scenario::ClockRollback {
        spend(0, 30_000);
        spend(22_000, 50_000);
    } else {
        spend(0, 50_000);
    }
    if scenario == Scenario::Rejoin {
        drop(resident.take());
    }
    reporter
        .flush(FlushMode::Due, now, crate::node::now)
        .await
        .unwrap();
    let node = reporter.signing_key.verifying_key().to_bytes();
    let NextUsageBatch::Ready(pending) = store.next_usage_batch(issuer, node).unwrap() else {
        panic!()
    };
    let ReportBody::Usage { records, .. } = &pending.batch.body else {
        panic!()
    };
    assert_eq!(records[0].priority_intervals, [DayIntervalMs(0, 50_000)]);
    if scenario == Scenario::InFlight {
        spend(50_000, 90_000);
    }
    state.lock().unwrap().priority_seconds = 40;
    let result = reporter.retry().await;
    assert_eq!(result.is_err(), scenario == Scenario::LostReceipt);
    assert_eq!(state.lock().unwrap().acknowledged_seq, 1);
    if scenario == Scenario::Rejoin {
        // A stopped account won't appear in the next heartbeat. Restart must
        // already have the covering balance once its outbox row is gone.
        let restored = store.initialize_control(now).unwrap();
        let quota = restored
            .quotas
            .iter()
            .find(|(key, _)| *key == (issuer, account))
            .unwrap()
            .1;
        assert_eq!(quota.balance.unwrap().remaining_priority_seconds, 40);
        assert_eq!(
            store.next_usage_batch(issuer, node).unwrap(),
            NextUsageBatch::Empty
        );
        assert_eq!(class(), Class::Priority);
    }
    reporter.refresh().await.unwrap();
    match scenario {
        Scenario::Rejoin => {
            resident = Some(reserve(8));
            reporter.lookup(&[account]).await.unwrap();
        }
        Scenario::LostReceipt => {
            assert_eq!(class(), Class::Priority);
            reporter.retry().await.unwrap();
        }
        Scenario::ClockRollback => spend(50_000, 82_000),
        Scenario::InFlight => {}
    }
    assert_eq!(
        class(),
        if scenario == Scenario::InFlight {
            Class::Standard
        } else {
            Class::Priority
        }
    );
    drop(resident);
    server.abort();
}
