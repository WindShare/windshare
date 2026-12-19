use super::*;
use std::collections::VecDeque;
use windshare_relay_access::{
    revocations::{self, RevocationBody, RevocationRequest, RevocationResult, RevokedCredential},
    ticket::TICKET_LIFETIME,
    trust::CLOCK_SKEW,
    usage::{STATUS_BATCH_ENTRIES, SyncWatermarks},
};

#[derive(Default)]
pub(super) struct Revocations {
    requests: Vec<RevocationBody>,
    responses: VecDeque<Result<RevocationResult, StatusCode>>,
    times: Vec<Instant>,
}

impl MockAuthority {
    pub(super) fn handle_revocations(
        &mut self,
        body: &[u8],
        now: u64,
    ) -> (StatusCode, Option<&'static str>, Vec<u8>) {
        let payload = trust::verify(
            revocations::REVOCATIONS_REQUEST_DOMAIN,
            body,
            &serde_json::from_slice::<RevocationRequest>(&body[..body.len() - 64])
                .unwrap()
                .node,
        )
        .unwrap();
        let request: RevocationRequest = serde_json::from_slice(payload).unwrap();
        assert!(request.valid());
        self.revocations.requests.push(request.body);
        self.revocations.times.push(Instant::now());
        let result = self
            .revocations
            .responses
            .pop_front()
            .unwrap_or(Err(StatusCode::SERVICE_UNAVAILABLE));
        match result {
            Ok(value) => (
                StatusCode::OK,
                None,
                self.sign_reply(
                    revocations::REVOCATIONS_RESPONSE_DOMAIN,
                    request.id,
                    request.node,
                    now,
                    value,
                ),
            ),
            Err(status) => (status, None, vec![]),
        }
    }
}

fn publish(signals: &SyncSignals, block_version: u64, revocation_seq: u64, recoveries: u64) {
    signals.publish(
        Some(SyncWatermarks {
            block_version,
            revocation_seq,
        }),
        recoveries,
    );
}

const BASE: Duration = Duration::from_millis(80);
const LONG: Duration = Duration::from_secs(5);

#[tokio::test]
async fn consecutive_superseded_rounds_back_off_across_page_success_and_new_targets() {
    let mut mock = MockAuthority::new(crate::node::now().unsigned_abs());
    mock.block_version = 1;
    mock.supersede_remaining = 3;
    mock.block_pages = vec![
        (1..=PAGE_ENTRIES)
            .map(|i| BlockEntry::Account((i as u128).to_be_bytes()))
            .collect(),
        vec![BlockEntry::Share([42; 12])],
    ];
    let harness = TestHarness::start(mock, false).await;
    let signals = SyncSignals::default();
    let updates = signals.blocks.subscribe();
    let access = harness.reporter.node.access.clone();
    let task = tokio::spawn(async move {
        harness
            .reporter
            .sync_blocks(updates, fast_sync_policy(BASE, LONG))
            .await;
    });
    publish(&signals, 1, 0, 0);
    wait_until(|| harness.state.lock().unwrap().block_requests.len() >= 4).await;
    publish(&signals, 9, 1, 0);
    let listener = signals.blocks.subscribe();
    publish(&signals, 9, 2, 0);
    assert!(!listener.has_changed().unwrap());
    wait_until(|| harness.state.lock().unwrap().block_requests.len() >= 6).await;
    publish(&signals, 10, 3, 1);
    wait_until(|| access.block_version(harness.issuer) == 10).await;
    drop(signals);
    task.await.unwrap();
    let state = harness.state.lock().unwrap();
    assert_eq!(
        state.block_requests.iter().map(|r| r.0).collect::<Vec<_>>(),
        [1, 1, 2, 2, 9, 9, 10, 10]
    );
    assert!(state.block_times[4] - state.block_times[3] >= BASE);
    assert!(state.block_times[6] - state.block_times[5] >= 2 * BASE);
    drop(state);
}

#[tokio::test]
async fn installed_block_snapshot_resets_superseded_contention_within_session() {
    let mut mock = MockAuthority::new(crate::node::now().unsigned_abs());
    mock.block_version = 2;
    mock.block_pages = vec![vec![BlockEntry::Share([42; 12])]];
    let signals = Arc::new(SyncSignals::default());
    let hook_signals = Arc::clone(&signals);
    mock.on_block_page_served = Some(Box::new(move |version, more, block_version| {
        if version == 2 && !more {
            publish(&hook_signals, 3, 0, 0);
            *block_version = 4;
        }
    }));
    let harness = TestHarness::start(mock, false).await;
    let updates = signals.blocks.subscribe();
    let access = harness.reporter.node.access.clone();
    let task = tokio::spawn(async move {
        harness
            .reporter
            .sync_blocks(updates, fast_sync_policy(LONG, LONG))
            .await;
    });
    publish(&signals, 1, 0, 0);
    // Without resetting contention on install, v3 -> Superseded(4) would sleep LONG (5s).
    tokio::time::timeout(
        Duration::from_secs(1),
        wait_until(|| access.block_version(harness.issuer) == 4),
    )
    .await
    .expect("completed snapshot must clear prior supersede backoff");
    harness.state.lock().unwrap().on_block_page_served = None;
    drop(signals);
    task.await.unwrap();
    assert_eq!(
        harness
            .state
            .lock()
            .unwrap()
            .block_requests
            .iter()
            .map(|r| r.0)
            .collect::<Vec<_>>(),
        [1, 2, 3, 4]
    );
}

#[tokio::test]
async fn revocation_rejection_and_rate_limits_hold_across_watermark_and_recovery_changes() {
    for status in [StatusCode::BAD_REQUEST, StatusCode::TOO_MANY_REQUESTS] {
        let mut mock = MockAuthority::new(crate::node::now().unsigned_abs());
        mock.revocations.responses = [Err(status), Ok(page(2))].into();
        let harness = TestHarness::start(mock, false).await;
        let access = harness.reporter.node.access.clone();
        let signals = SyncSignals::default();
        let updates = signals.revocations.subscribe();
        let task = tokio::spawn(async move {
            harness
                .reporter
                .sync_revocations(updates, fast_sync_policy(BASE, BASE))
                .await;
        });
        publish(&signals, 0, 1, 0);
        wait_until(|| {
            !harness
                .state
                .lock()
                .unwrap()
                .revocations
                .requests
                .is_empty()
        })
        .await;
        publish(&signals, 0, 2, 1);
        wait_until(|| access.revocation_seq(harness.issuer) == 2).await;
        drop(signals);
        task.await.unwrap();
        let state = harness.state.lock().unwrap();
        assert_eq!(state.revocations.requests.len(), 2);
        assert!(state.revocations.times[1] - state.revocations.times[0] >= BASE);
        drop(state);
    }
}

#[tokio::test]
async fn block_rejection_and_rate_limits_hold_across_version_changes() {
    for status in [StatusCode::BAD_REQUEST, StatusCode::TOO_MANY_REQUESTS] {
        let mut mock = MockAuthority::new(crate::node::now().unsigned_abs());
        mock.block_response = MockResponse::Error(status, None);
        let harness = TestHarness::start(mock, false).await;
        let signals = SyncSignals::default();
        let updates = signals.blocks.subscribe();
        let access = harness.reporter.node.access.clone();
        let task = tokio::spawn(async move {
            harness
                .reporter
                .sync_blocks(updates, fast_sync_policy(BASE, BASE))
                .await;
        });
        publish(&signals, 1, 0, 0);
        wait_until(|| !harness.state.lock().unwrap().block_requests.is_empty()).await;
        harness.state.lock().unwrap().block_response = MockResponse::Ok;
        publish(&signals, 2, 1, 1);
        wait_until(|| access.block_version(harness.issuer) == 2).await;
        drop(signals);
        task.await.unwrap();
        let state = harness.state.lock().unwrap();
        assert_eq!(state.block_requests, [(1, None), (2, None)]);
        assert!(state.block_times[1] - state.block_times[0] >= BASE);
        drop(state);
    }
}

fn entry(seq: u64) -> RevokedCredential {
    RevokedCredential {
        seq,
        credential: u128::from(seq).to_be_bytes(),
        expires_at: 1,
    }
}

fn page(seq: u64) -> RevocationResult {
    RevocationResult::Page {
        entries: vec![entry(seq)],
        more: false,
    }
}

fn run_revocations(
    reporter: Reporter,
    signals: &SyncSignals,
    base: Duration,
) -> tokio::task::JoinHandle<()> {
    let updates = signals.revocations.subscribe();
    tokio::spawn(async move {
        reporter
            .sync_revocations(updates, fast_sync_policy(base, LONG))
            .await;
    })
}

#[tokio::test]
async fn pages_commit_and_enforce_before_retrying_only_the_failed_cursor() {
    let mut mock = MockAuthority::new(crate::node::now().unsigned_abs());
    let mut entries: Vec<_> = (1..=1024).map(entry).collect();
    entries[0].credential = [10; 16];
    mock.revocations.responses = [
        Ok(RevocationResult::Page {
            entries,
            more: true,
        }),
        Err(StatusCode::SERVICE_UNAVAILABLE),
        Ok(page(1025)),
        Ok(page(1026)),
    ]
    .into();
    let harness = TestHarness::start(mock, false).await;
    let access = harness.reporter.node.access.clone();
    let share = ShareId::new([1; 12]).unwrap();
    let _resident = access.restore(share, harness.attribution).unwrap();
    let mut changes = access.changes();
    let signals = SyncSignals::default();
    let task = run_revocations(harness.reporter, &signals, LONG);
    publish(&signals, 0, 1, 0);
    wait_until(|| harness.state.lock().unwrap().revocations.requests.len() == 2).await;
    assert!(!access.allowed(share, harness.attribution));
    assert!(changes.has_changed().unwrap());
    changes.borrow_and_update();
    let restored = harness.store.initialize_control(harness.wall_now).unwrap();
    let log = &restored.revocations[&harness.issuer];
    assert_eq!(log.seq, 1024);
    assert_eq!(log.credentials.len(), 1024);
    assert!(log.credentials[&[10; 16]] >= harness.wall_now + 360);
    publish(&signals, 7, 1026, 0);
    tokio::time::sleep(Duration::from_millis(25)).await;
    assert_eq!(harness.state.lock().unwrap().revocations.requests.len(), 2);
    publish(&signals, 7, 1026, 1);
    wait_until(|| access.revocation_seq(harness.issuer) == 1026).await;
    assert!(!changes.has_changed().unwrap());
    drop(signals);
    task.await.unwrap();
    let state = harness.state.lock().unwrap();
    assert!(matches!(
        state.revocations.requests.as_slice(),
        [
            RevocationBody::Pull { since_seq: 0 },
            RevocationBody::Pull { since_seq: 1024 },
            RevocationBody::Pull { since_seq: 1024 },
            RevocationBody::Pull { since_seq: 1025 }
        ]
    ));
    drop(state);
}

#[tokio::test]
async fn fresh_node_skips_expired_history_and_follows_head_past_advertised_target() {
    let mut mock = MockAuthority::new(crate::node::now().unsigned_abs());
    mock.revocations.responses = [
        Ok(RevocationResult::Gap {
            floor_seq: 2000,
            head_seq: 2001,
        }),
        Ok(page(2001)),
    ]
    .into();
    let harness = TestHarness::start(mock, false).await;
    let access = harness.reporter.node.access.clone();
    let signals = SyncSignals::default();
    let task = run_revocations(harness.reporter, &signals, LONG);
    publish(&signals, 0, 1, 0);
    wait_until(|| access.revocation_seq(harness.issuer) == 2001).await;
    drop(signals);
    task.await.unwrap();
    let state = harness.state.lock().unwrap();
    assert!(matches!(
        state.revocations.requests.as_slice(),
        [
            RevocationBody::Pull { since_seq: 0 },
            RevocationBody::Pull { since_seq: 2000 }
        ]
    ));
    drop(state);
}

#[tokio::test]
async fn gap_checks_every_resident_batch_before_the_floor_can_advance() {
    let mut mock = MockAuthority::new(crate::node::now().unsigned_abs());
    let gap = || {
        Ok(RevocationResult::Gap {
            floor_seq: 42,
            head_seq: 42,
        })
    };
    let checked = |id| {
        Ok(RevocationResult::Checked {
            revoked: vec![u128::to_be_bytes(id)],
        })
    };
    mock.revocations.responses = [
        gap(),
        checked(1),
        checked(2),
        gap(),
        checked(1),
        checked(1025),
    ]
    .into();
    let harness = TestHarness::start(mock, false).await;
    let access = harness.reporter.node.access.clone();
    let mut residents = Vec::new();
    for id in 1..=STATUS_BATCH_ENTRIES + 1 {
        let mut bytes = [0; 12];
        bytes[..8].copy_from_slice(&(id as u64).to_be_bytes());
        residents.push(
            access
                .restore(
                    ShareId::new(bytes).unwrap(),
                    Attribution::Account {
                        issuer: harness.issuer,
                        account: [99; 16],
                        credential: (id as u128).to_be_bytes(),
                    },
                )
                .unwrap(),
        );
    }
    let allowed =
        |i: usize| access.allowed(ShareId::new([1; 12]).unwrap(), residents[i].attribution());
    let signals = SyncSignals::default();
    let task = run_revocations(harness.reporter, &signals, LONG);
    publish(&signals, 0, 1, 0);
    wait_until(|| harness.state.lock().unwrap().revocations.requests.len() == 3).await;
    assert!(allowed(0));
    assert_eq!(access.revocation_seq(harness.issuer), 0);
    assert!(
        harness
            .store
            .initialize_control(harness.wall_now)
            .unwrap()
            .revocations
            .is_empty()
    );
    publish(&signals, 0, 1, 1);
    wait_until(|| access.revocation_seq(harness.issuer) == 42).await;
    drop(signals);
    task.await.unwrap();
    assert!(!allowed(0));
    assert!(allowed(1));
    assert!(!allowed(1024));
    // Checked revocations survive past grace_expiry across the full ticket validity window
    // even after the resident share drops and before any follow-up Pull finishes.
    drop(residents);
    let after_gap = harness.store.initialize_control(harness.wall_now).unwrap();
    let checked_log = &after_gap.revocations[&harness.issuer];
    for id in [1u128, 1025] {
        assert!(
            checked_log.credentials[&id.to_be_bytes()]
                >= harness.wall_now + TICKET_LIFETIME + CLOCK_SKEW
        );
    }
    assert!(!access.has_expired_revocations(harness.wall_now + 3600));
    let state = harness.state.lock().unwrap();
    assert_eq!(state.revocations.requests.len(), 6);
    assert!(
        matches!(&state.revocations.requests[1], RevocationBody::Check { credentials } if credentials.len() == STATUS_BATCH_ENTRIES)
    );
    assert!(
        matches!(&state.revocations.requests[2], RevocationBody::Check { credentials } if credentials.len() == 1)
    );
    drop(state);
}

#[tokio::test]
async fn malformed_signed_pages_back_off_at_the_last_durable_cursor() {
    let invalid_page = |entries| {
        Ok(RevocationResult::Page {
            entries,
            more: false,
        })
    };
    let mut mock = MockAuthority::new(crate::node::now().unsigned_abs());
    mock.revocations.responses = [
        Ok(page(1)),
        invalid_page(vec![]),
        invalid_page(vec![entry(1)]),
        invalid_page(vec![entry(3), entry(2)]),
        invalid_page(vec![RevokedCredential {
            credential: [0; 16],
            ..entry(2)
        }]),
        Ok(RevocationResult::Page {
            entries: vec![entry(2)],
            more: true,
        }),
        Ok(RevocationResult::Gap {
            floor_seq: 1,
            head_seq: 3,
        }),
        Ok(RevocationResult::Gap {
            floor_seq: 4,
            head_seq: 3,
        }),
        Ok(RevocationResult::Checked { revoked: vec![] }),
        Ok(page(2)),
    ]
    .into();
    let harness = TestHarness::start(mock, false).await;
    let access = harness.reporter.node.access.clone();
    let signals = SyncSignals::default();
    let updates = signals.revocations.subscribe();
    let base = Duration::from_millis(15);
    let task = tokio::spawn(async move {
        harness
            .reporter
            .sync_revocations(updates, fast_sync_policy(base, base))
            .await;
    });
    publish(&signals, 0, 2, 0);
    wait_until(|| access.revocation_seq(harness.issuer) == 2).await;
    drop(signals);
    task.await.unwrap();
    let state = harness.state.lock().unwrap();
    assert_eq!(state.revocations.requests.len(), 10);
    assert!(
        state.revocations.requests[1..]
            .iter()
            .all(|r| matches!(r, RevocationBody::Pull { since_seq: 1 }))
    );
    assert!(
        state.revocations.times[1..]
            .windows(2)
            .all(|p| p[1] - p[0] >= base)
    );
    drop(state);
}

#[tokio::test]
async fn housekeeping_avoids_io_until_unprotected_expiry_and_keeps_the_cursor() {
    use crate::node::access::RevocationState;
    use futures_util::FutureExt;
    let mock = MockAuthority::new(crate::node::now().unsigned_abs());
    let generation = mock.generation;
    let harness = TestHarness::start(mock, false).await;
    let reporter = harness.reporter;
    let access = &reporter.node.access;
    let issuer = harness.issuer;
    let now = harness.wall_now;
    reporter
        .persist_generation(generation)
        .now_or_never()
        .expect("already installed")
        .unwrap();
    access
        .apply_revocations(
            issuer,
            RevocationState {
                seq: 3,
                credentials: [([10; 16], now + 1)].into(),
            },
            |page| harness.store.save_revocations(issuer, page),
        )
        .unwrap();
    reporter
        .prune_revocations(now)
        .now_or_never()
        .expect("nothing expired")
        .unwrap();
    let live = access
        .restore(ShareId::new([1; 12]).unwrap(), harness.attribution)
        .unwrap();
    reporter
        .prune_revocations(now + 1)
        .now_or_never()
        .expect("still protected")
        .unwrap();
    drop(live);
    reporter.prune_revocations(now + 1).await.unwrap();
    assert!(!access.has_expired_revocations(now + 1));
    let restored = harness.store.initialize_control(now + 1).unwrap();
    assert_eq!(
        restored.revocations[&issuer],
        RevocationState {
            seq: 3,
            ..RevocationState::default()
        }
    );
}
