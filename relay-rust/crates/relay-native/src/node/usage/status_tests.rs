use super::*;
use crate::node::usage::reporting::{FixedClock, ReportSchedule};
use std::collections::BTreeSet;
use tokio::time::Instant;
use windshare_relay_access::usage::STATUS_BATCH_ENTRIES;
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
    rotation.select(residents.clone());
    residents.remove(&account(1));
    residents.remove(&account(limit));
    let second = rotation.select(residents.clone());
    assert!(second.contains(&account(limit + 1)));
    assert!(second.contains(&account(limit + 4)));
    let third = rotation.select(residents);
    assert!(third.contains(&account(limit - 2)));
    assert!(third.contains(&account(limit - 1)));
}
