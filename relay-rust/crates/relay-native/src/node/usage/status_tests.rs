use super::*;
use crate::node::usage::reporting::{FixedClock, ReportSchedule};
use std::collections::BTreeSet;
use tokio::time::Instant;
use windshare_relay_access::{entitlement::ENTITLEMENT_LIFETIME, usage::STATUS_BATCH_ENTRIES};
use windshare_relay_core::identifiers::ShareId;

fn account(id: u32) -> AccountId {
    u128::from(id).to_be_bytes()
}

fn share(id: u32) -> ShareId {
    let mut bytes = [0; 12];
    bytes[8..].copy_from_slice(&id.to_be_bytes());
    ShareId::new(bytes).unwrap()
}

#[tokio::test]
async fn signed_status_consumes_only_completed_egress_windows() {
    use std::time::Duration;
    let now = crate::node::now().unsigned_abs();
    let state = Arc::new(Mutex::new(FakeAuthority::new(now, 1024, false)));
    let (url, server) = spawn_fake_authority(Arc::clone(&state)).await;
    let dir = tempfile::tempdir().unwrap();
    let (reporter, _, _) = cycle_reporter(dir.path(), &state.lock().unwrap(), url, None);
    let metrics = &reporter.node.metrics;
    tokio::time::pause();
    tokio::select! {
        biased;
        () = reporter.egress.run(metrics) => panic!("sampler terminated"),
        () = async {
            metrics.wire(100);
            tokio::time::sleep(Duration::from_secs(2)).await;
            assert_eq!(reporter.egress.take(), (None, 0));
            metrics.wire(25);
            tokio::time::sleep(Duration::from_secs(3)).await;
        } => {}
    }
    tokio::time::resume();
    for expected in [Some(200), None] {
        reporter.refresh().await.unwrap();
        let batch = state.lock().unwrap().last_status.take().unwrap();
        let ReportBody::Status {
            peak_5s_egress_bps,
            load,
            ..
        } = batch.body
        else {
            panic!("expected signed status");
        };
        assert_eq!(load.wire_bytes, 125);
        assert_eq!(peak_5s_egress_bps, expected);
    }
    server.abort();
}

#[tokio::test]
async fn successful_heartbeats_cover_every_resident_without_skipping_a_failed_batch() {
    const ACCOUNTS: u32 = 2_500;
    let now = crate::node::now().unsigned_abs();
    let state = Arc::new(Mutex::new(FakeAuthority::new(now, 1024, false)));
    let (url, server) = spawn_fake_authority(Arc::clone(&state)).await;
    let dir = tempfile::tempdir().unwrap();
    let (reporter, store, _) = cycle_reporter(dir.path(), &state.lock().unwrap(), url, None);
    let issuer = reporter.authority.issuer().unwrap();
    store.sync_usage_cursor(issuer, 0).unwrap();
    let access = &reporter.node.access;
    let residents: Vec<_> = (1..=ACCOUNTS)
        .map(|id| {
            access
                .restore(
                    share(id),
                    Attribution::Account {
                        issuer,
                        account: account(id),
                        credential: [1; 16],
                    },
                )
                .unwrap()
        })
        .collect();
    let _anonymous = access
        .restore(share(ACCOUNTS + 1), Attribution::Anonymous)
        .unwrap();
    let signals = sync::SyncSignals::default();
    let mut schedule = ReportSchedule::new(Instant::now());
    let mut seen = BTreeSet::new();
    let mut failed = None;
    for fail in [false, true, false, false] {
        state.lock().unwrap().fail_status = fail.then_some(hyper::StatusCode::SERVICE_UNAVAILABLE);
        let clock = FixedClock::new(schedule.next_status(), now);
        reporter.step_reports(&mut schedule, &signals, &clock).await;
        let batch = state.lock().unwrap().last_status.take().unwrap();
        assert!(batch.valid());
        let ReportBody::Status {
            resident_accounts,
            load,
            ..
        } = batch.body
        else {
            unreachable!()
        };
        assert_eq!(load.resident_shares, u64::from(ACCOUNTS + 1));
        assert_eq!(resident_accounts.len(), STATUS_BATCH_ENTRIES);
        assert!(resident_accounts.windows(2).all(|pair| pair[0] < pair[1]));
        if fail {
            failed = Some(resident_accounts);
        } else {
            assert_eq!(schedule.status_attempts(), 0);
            if let Some(retry) = failed.take() {
                assert_eq!(resident_accounts, retry);
            }
            seen.extend(resident_accounts);
        }
    }
    assert_eq!(seen, (1..=ACCOUNTS).map(account).collect());
    drop(residents);
    server.abort();
}

#[test]
fn rotation_continues_past_deleted_ids_and_remembers_the_wrap_position() {
    let limit = u32::try_from(STATUS_BATCH_ENTRIES).unwrap();
    let mut rotation = status::Rotation::new();
    let mut residents: BTreeSet<_> = (1..=limit + 4).map(account).collect();
    rotation.select(residents.clone(), status::Demand::default);
    residents.remove(&account(1));
    residents.remove(&account(limit));
    let second = rotation.select(residents.clone(), status::Demand::default);
    assert!(second.contains(&account(limit + 1)));
    assert!(second.contains(&account(limit + 4)));
    let third = rotation.select(residents, status::Demand::default);
    assert!(third.contains(&account(limit - 2)));
    assert!(third.contains(&account(limit - 1)));
}

#[test]
fn a_single_batch_never_needs_a_scheduler_or_lookup_snapshot() {
    let limit = u32::try_from(STATUS_BATCH_ENTRIES).unwrap();
    let mut rotation = status::Rotation::new();
    for count in [0, 1, limit] {
        let all = (1..=count).map(account).collect();
        let selected = rotation.select(all, || panic!("unnecessary demand snapshot"));
        assert!(selected.into_iter().eq((1..=count).map(account)));
    }
}

#[test]
fn live_lanes_lookups_and_debits_keep_their_place_only_while_needed() {
    let now = crate::node::now().unsigned_abs();
    let authority = FakeAuthority::new(now, 1024, false);
    let dir = tempfile::tempdir().unwrap();
    let (reporter, _, _) = cycle_reporter(dir.path(), &authority, "http://localhost".into(), None);
    let issuer = reporter.authority.issuer().unwrap();
    let attribution = |issuer, id| Attribution::Account {
        issuer,
        account: account(id),
        credential: [1; 16],
    };
    let governor = &reporter.node.governor;
    let lanes = [
        governor.test_lane(1, attribution(issuer, 2_500)),
        governor.test_lane(2, attribution(issuer, 2_500)),
        governor.test_lane(3, attribution([42; 32], 2_497)),
        governor.test_lane(4, Attribution::Anonymous),
    ];
    let requests = &reporter.node.usage.lookups;
    for id in [2_499, 2_500, 2_501] {
        requests.enqueue(issuer, account(id));
    }
    governor.test_record_service(PrioritySpan {
        account: account(2_498),
        start_ms: now * MILLIS_PER_SECOND,
        end_ms: now * MILLIS_PER_SECOND + 1,
    });
    let mut rotation = status::Rotation::new();
    let mut seen = BTreeSet::new();
    for _ in 0..3 {
        let demand = reporter.status_demand(issuer, now);
        assert_eq!(demand.forwarding, [account(2_500)].into());
        let batch = rotation.select((1..=2_500).map(account).collect(), || demand);
        assert!(batch.windows(2).all(|pair| pair[0] < pair[1]));
        for id in 2_498..=2_500 {
            assert!(batch.contains(&account(id)));
        }
        seen.extend(batch);
    }
    assert_eq!(seen, (1..=2_500).map(account).collect());
    assert_eq!(requests.pending_len(), 3);
    drop(lanes);
    let demand = reporter.status_demand(issuer, now + DAY_SECONDS);
    assert!(demand.forwarding.is_empty());
    assert!(!demand.pending.contains(&account(2_498)));
}

#[test]
fn saturation_preserves_live_renewals_and_rotates_both_background_groups() {
    const RESIDENTS: u32 = 6_000;
    let mut rotation = status::Rotation::new();
    let mut seen = BTreeSet::new();
    let mut last = BTreeMap::new();
    for beat in 0..20 {
        let batch = rotation.select((1..=RESIDENTS).map(account).collect(), || status::Demand {
            forwarding: (2_501..=RESIDENTS).map(account).collect(),
            pending: (1_001..=2_500).map(account).collect(),
        });
        assert_eq!(batch.len(), STATUS_BATCH_ENTRIES);
        assert!(batch.windows(2).all(|pair| pair[0] < pair[1]));
        for id in batch {
            seen.insert(id);
            last.insert(id, beat);
        }
        if (beat + 1) * REPORT_INTERVAL_SECONDS >= ENTITLEMENT_LIFETIME {
            for id in 2_501..=RESIDENTS {
                assert!(
                    (beat + 1 - last[&account(id)]) * REPORT_INTERVAL_SECONDS
                        < ENTITLEMENT_LIFETIME
                );
            }
        }
    }
    assert_eq!(seen, (1..=RESIDENTS).map(account).collect());
}

#[test]
fn empty_groups_release_their_last_slot_to_live_renewals() {
    let beats = (ENTITLEMENT_LIFETIME - 1) / REPORT_INTERVAL_SECONDS;
    let limit = u32::try_from(STATUS_BATCH_ENTRIES).unwrap();
    for (pending, idle) in [(0, 0), (0, limit), (limit, 0), (limit, limit)] {
        let live_slots = limit - u32::from(pending > 0) - u32::from(idle > 0);
        let live = live_slots * u32::try_from(beats).unwrap();
        let mut rotation = status::Rotation::new();
        let mut seen = BTreeSet::new();
        for _ in 0..beats {
            let batch = rotation.select((1..=live + pending + idle).map(account).collect(), || {
                status::Demand {
                    forwarding: (1..=live).map(account).collect(),
                    pending: (live + 1..=live + pending).map(account).collect(),
                }
            });
            seen.extend(batch);
        }
        assert!((1..=live).all(|id| seen.contains(&account(id))));
        assert!(pending == 0 || seen.contains(&account(live + 1)));
        assert!(idle == 0 || seen.contains(&account(live + pending + 1)));
    }
}

#[test]
fn rounding_at_a_full_sweep_never_crowds_out_a_small_group() {
    let total = u32::try_from(2 * STATUS_BATCH_ENTRIES).unwrap();
    for (live, queued) in [(0, 1), (1, 0), (1, 1), (1, total - 2), (total - 2, 1)] {
        let mut rotation = status::Rotation::new();
        let batch = rotation.select((1..=total).map(account).collect(), || status::Demand {
            forwarding: (1..=live).map(account).collect(),
            pending: (live + 1..=live + queued).map(account).collect(),
        });
        assert_eq!(batch.len(), STATUS_BATCH_ENTRIES);
        assert!(batch.windows(2).all(|pair| pair[0] < pair[1]));
        assert!(batch.contains(&account(1)));
        assert!(batch.contains(&account(live + 1)));
        assert!(batch.contains(&account(live + queued + 1)));
    }
}
