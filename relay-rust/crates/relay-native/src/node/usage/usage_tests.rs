use super::{outbox::FlushMode, *};
use crate::{
    Database, Endpoint,
    node::{Identity, Runtime},
    storage::node_control::NextUsageBatch,
};
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use std::{num::NonZeroU64, path::Path};
use windshare_relay_access::{
    Attribution,
    usage::{Batch, ReportBody, UsageRecord},
};

#[path = "clock_tests.rs"]
mod clock;
#[path = "lookup_reporting_tests.rs"]
mod lookup_reporting;
#[path = "priority_tests.rs"]
mod priority;
#[path = "settlement_tests.rs"]
mod settlement;
#[path = "status_tests.rs"]
mod status_reporting;

impl Reporter {
    async fn refresh(&self) -> Result<outbox::StatusRefresh, backoff::AuthorityError> {
        self.refresh_status(&mut status::Rotation::new()).await
    }
}

impl Collector {
    fn request_entitlement(&self, attribution: Attribution) {
        self.request_refresh_if_stale(attribution, |_, _| Allowance::Stale);
    }
}

#[test]
fn only_reporting_accounts_need_a_quota_read_and_only_stale_ones_enqueue() {
    let collector = Collector::default();
    let issuer = [1; 32];
    let account = Attribution::Account {
        issuer,
        account: [2; 16],
        credential: [3; 16],
    };
    let unexpected = |_, _| panic!("ineligible account read the quota cache");
    collector.request_refresh_if_stale(account, unexpected);
    collector.configure(issuer);
    for attribution in [
        Attribution::Anonymous,
        Attribution::Credential {
            principal: [4; 16],
            credential: [5; 16],
        },
        Attribution::Account {
            issuer: [6; 32],
            account: [2; 16],
            credential: [3; 16],
        },
    ] {
        collector.request_refresh_if_stale(attribution, unexpected);
    }
    for allowance in [
        Allowance::Available,
        Allowance::PrioritySpent,
        Allowance::Spent,
    ] {
        collector.request_refresh_if_stale(account, |_, _| allowance);
    }
    assert!(!collector.lookups.has_pending());
    collector.request_entitlement(account);
    collector.request_entitlement(account);
    assert_eq!(collector.take_entitlement_requests(), [[2; 16]]);
}

fn usage_store(path: &Path) -> Database {
    let relay = Endpoint::parse("ws://localhost:8787/v2/ws")
        .unwrap()
        .identity;
    let store = Database::open(path, relay).unwrap();
    store.initialize_control(0).unwrap();
    store
}

#[test]
fn only_actual_writes_in_a_forwarding_scope_count_and_midnight_splits_days() {
    let collector = Collector::default();
    collector.configure([1; 32]);
    let meter = Meter::default();
    let account = Attribution::Account {
        issuer: [1; 32],
        account: [2; 16],
        credential: [3; 16],
    };
    meter.record(&collector, 1000, DAY_SECONDS - 1);
    let scope = meter.enter(account);
    meter.record(&collector, 7, DAY_SECONDS - 1);
    meter.record(&collector, 9, DAY_SECONDS);
    drop(scope);
    meter.record(&collector, 2000, DAY_SECONDS);
    let records = collector.drain_all();
    assert_eq!(records.len(), 2);
    assert_eq!(
        records[&([1; 32], [2; 16], 0)],
        PendingUsage {
            priority_intervals: Vec::new(),
            bytes: 7,
            first_recorded_at: DAY_SECONDS - 1,
        }
    );
    assert_eq!(
        records[&([1; 32], [2; 16], 1)],
        PendingUsage {
            priority_intervals: Vec::new(),
            bytes: 9,
            first_recorded_at: DAY_SECONDS,
        }
    );
    collector.restore(records.clone());
    assert_eq!(collector.drain_all(), records);
}

#[test]
fn micro_usage_coalesces_until_threshold_age_midnight_or_shutdown() {
    let collector = Collector::default();
    let issuer = [1; 32];
    collector.configure(issuer);
    let small_account = Attribution::Account {
        issuer,
        account: [2; 16],
        credential: [3; 16],
    };
    let bulk_account = Attribution::Account {
        issuer,
        account: [4; 16],
        credential: [5; 16],
    };

    let t0 = DAY_SECONDS + 100;
    collector.record(small_account, 4096, t0);
    collector.record(
        bulk_account,
        usize::try_from(MICRO_USAGE_FLUSH_BYTES).unwrap(),
        t0,
    );

    // Bulk transfer flushes on the first tick while sub-threshold micro-usage stays coalesced.
    let first = collector.drain_due(t0 + 60);
    assert_eq!(first.ready.len(), 1);
    assert_eq!(
        first.ready[&(issuer, [4; 16], 1)].bytes,
        MICRO_USAGE_FLUSH_BYTES
    );
    assert_eq!(first.deferred_records, 1);
    assert_eq!(first.deferred_bytes, 4096);

    // Additional micro-usage accumulates without resetting first_recorded_at.
    collector.record(small_account, 2048, t0 + 120);
    let still_deferred = collector.drain_due(t0 + MICRO_USAGE_MAX_AGE_SECONDS - 1);
    assert_eq!(still_deferred.ready.len(), 0);
    assert_eq!(still_deferred.deferred_records, 1);
    assert_eq!(still_deferred.deferred_bytes, 6144);

    // Once MICRO_USAGE_MAX_AGE_SECONDS elapses, the coalesced total flushes.
    let aged = collector.drain_due(t0 + MICRO_USAGE_MAX_AGE_SECONDS);
    assert_eq!(aged.ready.len(), 1);
    assert_eq!(
        aged.ready[&(issuer, [2; 16], 1)],
        PendingUsage {
            priority_intervals: Vec::new(),
            bytes: 6144,
            first_recorded_at: t0,
        }
    );
    assert_eq!(aged.deferred_records, 0);

    // Restoring failed flushes preserves the original first_recorded_at timestamp.
    collector.restore(aged.ready);
    let retried = collector.drain_due(t0 + MICRO_USAGE_MAX_AGE_SECONDS);
    assert_eq!(retried.ready.len(), 1);

    // Crossing UTC midnight flushes yesterday's micro-usage immediately.
    collector.record(small_account, 512, 2 * DAY_SECONDS - 10);
    let across_midnight = collector.drain_due(2 * DAY_SECONDS + 5);
    assert_eq!(across_midnight.ready.len(), 1);
    assert_eq!(across_midnight.ready[&(issuer, [2; 16], 1)].bytes, 512);
}

#[tokio::test]
async fn flush_reads_the_clock_after_draining_midnight_usage() {
    let directory = tempfile::tempdir().unwrap();
    let store = usage_store(&directory.path().join("usage.db"));
    let issuer = [1; 32];
    let account = [2; 16];
    store.sync_usage_cursor(issuer, 0).unwrap();
    let reporter = Reporter::new(
        Runtime::default(),
        store.clone(),
        Identity::generate().unwrap().key(),
        Authority {
            url: "http://localhost".into(),
            issuer: URL_SAFE_NO_PAD.encode(issuer),
        },
        None,
    )
    .unwrap();
    let collector = &reporter.node.usage;
    let attribution = Attribution::Account {
        issuer,
        account,
        credential: [3; 16],
    };
    collector.record(attribution, 7, DAY_SECONDS - 1);
    collector.record(attribution, 9, DAY_SECONDS);

    reporter
        .flush(FlushMode::All, DAY_SECONDS, || {
            collector.record(attribution, 11, DAY_SECONDS);
            i64::try_from(DAY_SECONDS).unwrap()
        })
        .await
        .unwrap();

    let node = reporter.signing_key.verifying_key().to_bytes();
    let NextUsageBatch::Ready(pending) = store.next_usage_batch(issuer, node).unwrap() else {
        panic!("expected flushed usage batch");
    };
    assert_eq!(pending.batch.created_at, DAY_SECONDS);
    assert_eq!(
        pending.batch.body,
        ReportBody::Usage {
            seq: NonZeroU64::new(1).unwrap(),
            records: vec![
                UsageRecord {
                    priority_intervals: Vec::new(),
                    account,
                    day: 0,
                    bytes: 7
                },
                UsageRecord {
                    priority_intervals: Vec::new(),
                    account,
                    day: 1,
                    bytes: 9
                },
            ],
        }
    );
    assert_eq!(
        collector.drain_all(),
        BTreeMap::from([(
            (issuer, account, 1),
            PendingUsage {
                priority_intervals: Vec::new(),
                bytes: 11,
                first_recorded_at: DAY_SECONDS,
            },
        )])
    );
}

#[test]
fn persisted_batches_retain_sequence_ids_and_bytes_across_process_restart() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("usage.db");
    let store = usage_store(&path);
    let issuer = [3; 32];
    let node = [2; 32];
    let records = vec![UsageRecord {
        priority_intervals: Vec::new(),
        account: [4; 16],
        day: 0,
        bytes: 17,
    }];
    store.sync_usage_cursor(issuer, 0).unwrap();
    store
        .enqueue_usage(issuer, node, DAY_SECONDS, std::slice::from_ref(&records))
        .unwrap();
    let NextUsageBatch::Ready(first) = store.next_usage_batch(issuer, node).unwrap() else {
        panic!("expected stamped usage batch");
    };
    drop(store);

    let store = usage_store(&path);
    assert_eq!(
        store.next_usage_batch(issuer, node).unwrap(),
        NextUsageBatch::Ready(first.clone())
    );
    store
        .acknowledge_usage(issuer, first.slot, first.seq.get())
        .unwrap();
    assert_eq!(
        store.next_usage_batch(issuer, node).unwrap(),
        NextUsageBatch::Empty
    );
}

#[test]
fn unusable_outbox_entries_are_preserved_without_blocking_the_next_batch() {
    let directory = tempfile::tempdir().unwrap();
    let path = directory.path().join("usage.db");
    let store = usage_store(&path);
    let issuer = [3; 32];
    let node = [2; 32];
    let good_records = vec![UsageRecord {
        priority_intervals: Vec::new(),
        account: [4; 16],
        day: 0,
        bytes: 17,
    }];
    let invalid_records = vec![UsageRecord {
        priority_intervals: Vec::new(),
        account: [4; 16],
        day: 1,
        bytes: 17,
    }];
    store.sync_usage_cursor(issuer, 0).unwrap();

    assert!(
        store
            .enqueue_usage(
                issuer,
                node,
                DAY_SECONDS - 1,
                &[good_records.clone(), invalid_records.clone()]
            )
            .is_err()
    );
    assert_eq!(
        store.next_usage_batch(issuer, node).unwrap(),
        NextUsageBatch::Empty
    );

    let old_node = [5; 32];
    store
        .enqueue_usage(
            issuer,
            old_node,
            DAY_SECONDS - 1,
            std::slice::from_ref(&good_records),
        )
        .unwrap();
    drop(store);

    // Seed an invalid record row and a damaged JSON row outside the checked enqueue path.
    let created_at = i64::try_from(DAY_SECONDS - 1).unwrap();
    let invalid_json = serde_json::to_vec(&invalid_records).unwrap();
    let sql = rusqlite::Connection::open(&path).unwrap();
    sql.execute(
        "INSERT INTO usage_outbox (issuer,node,created_at,records,seq,batch_id)
         VALUES(?1,?2,?3,?4,NULL,NULL)",
        rusqlite::params![
            issuer.as_slice(),
            node.as_slice(),
            created_at,
            &invalid_json
        ],
    )
    .unwrap();
    sql.execute(
        "INSERT INTO usage_outbox (issuer,node,created_at,records,seq,batch_id)
         VALUES(?1,?2,?3,?4,NULL,NULL)",
        rusqlite::params![
            issuer.as_slice(),
            node.as_slice(),
            created_at,
            b"{".as_slice()
        ],
    )
    .unwrap();
    drop(sql);

    let store = usage_store(&path);
    store
        .enqueue_usage(
            issuer,
            node,
            DAY_SECONDS,
            std::slice::from_ref(&good_records),
        )
        .unwrap();
    let NextUsageBatch::Ready(pending) = store.next_usage_batch(issuer, node).unwrap() else {
        panic!("expected usable batch after quarantining bad entries");
    };
    assert_eq!(pending.seq.get(), 1);
    assert_eq!(
        pending.batch.body,
        ReportBody::Usage {
            seq: NonZeroU64::new(1).unwrap(),
            records: good_records,
        }
    );
    drop(store);

    let store = usage_store(&path);
    assert_eq!(
        store.next_usage_batch(issuer, node).unwrap(),
        NextUsageBatch::Ready(pending.clone())
    );
    store
        .acknowledge_usage(issuer, pending.slot, pending.seq.get())
        .unwrap();
    assert_eq!(
        store.next_usage_batch(issuer, node).unwrap(),
        NextUsageBatch::Empty
    );

    let sql = rusqlite::Connection::open(&path).unwrap();
    let mut statement = sql
        .prepare("SELECT reason FROM usage_outbox_quarantine ORDER BY slot")
        .unwrap();
    let reasons: Vec<String> = statement
        .query_map([], |row| row.get(0))
        .unwrap()
        .collect::<rusqlite::Result<_>>()
        .unwrap();
    assert_eq!(
        reasons,
        vec![
            "node_identity_mismatch",
            "invalid_usage_batch",
            "invalid_json",
        ]
    );
}

struct FakeAuthority {
    root: ed25519_dalek::SigningKey,
    signing: ed25519_dalek::SigningKey,
    generation: windshare_relay_access::trust::Generation,
    certificate: String,
    daily_limit: u64,
    fail_usage: bool,
    lose_receipt: bool,
    priority_seconds: u64,
    fail_status: Option<hyper::StatusCode>,
    omit_from_status: Option<AccountId>,
    fail_lookup: Option<hyper::StatusCode>,
    block_version: u64,
    used_bytes: u64,
    received_priority_ms: BTreeMap<AccountId, u64>,
    entitlement_version: u64,
    acknowledged_seq: u64,
    last_digest: Option<[u8; 32]>,
    order: Vec<&'static str>,
    lookup_batches: Vec<Vec<[u8; 16]>>,
    seen_seqs: Vec<u64>,
    status_builds: Vec<Option<windshare_relay_access::build::NodeBuild>>,
    last_status: Option<Batch>,
    on_request: Option<Box<dyn FnMut(&'static str) + Send>>,
}

enum FakeResponse {
    Ok(Vec<u8>),
    Status(hyper::StatusCode),
}

impl FakeAuthority {
    fn new(now: u64, daily_limit: u64, fail_usage: bool) -> Self {
        use windshare_relay_access::trust::Generation;
        let root = ed25519_dalek::SigningKey::from_bytes(&[11; 32]);
        let signing = ed25519_dalek::SigningKey::from_bytes(&[12; 32]);
        let generation = Generation {
            issuer: root.verifying_key().to_bytes(),
            number: 1,
            key: signing.verifying_key().to_bytes(),
            not_before: now.saturating_sub(60),
            expires_at: now.saturating_add(DAY_SECONDS),
        };
        let certificate = URL_SAFE_NO_PAD.encode(generation.certify(&root).unwrap());
        Self {
            root,
            signing,
            generation,
            certificate,
            daily_limit,
            fail_usage,
            lose_receipt: false,
            priority_seconds: 600,
            fail_status: None,
            omit_from_status: None,
            fail_lookup: None,
            block_version: 3,
            used_bytes: 0,
            received_priority_ms: BTreeMap::new(),
            entitlement_version: 0,
            acknowledged_seq: 0,
            last_digest: None,
            order: Vec::new(),
            lookup_batches: Vec::new(),
            seen_seqs: Vec::new(),
            status_builds: Vec::new(),
            last_status: None,
            on_request: None,
        }
    }

    fn entitlements(
        &mut self,
        resident_accounts: &[[u8; 16]],
        now: u64,
    ) -> Vec<windshare_relay_access::usage::AccountEntitlement> {
        use windshare_relay_access::{
            entitlement::{ENTITLEMENT_LIFETIME, Entitlement},
            usage::AccountEntitlement,
        };
        let day = now / DAY_SECONDS;
        let remaining = self.daily_limit.saturating_sub(self.used_bytes);
        resident_accounts
            .iter()
            .map(|&account| {
                self.entitlement_version += 1;
                AccountEntitlement {
                    account,
                    entitlement: Entitlement {
                        version: self.entitlement_version,
                        day,
                        valid_until: now
                            .saturating_add(ENTITLEMENT_LIFETIME)
                            .min((day + 1) * DAY_SECONDS),
                        remaining_bytes: remaining,
                        remaining_priority_seconds: self.priority_seconds,
                    },
                }
            })
            .collect()
    }

    fn handle(&mut self, body: &[u8], now: u64) -> FakeResponse {
        use sha2::{Digest, Sha256};
        use windshare_relay_access::{
            trust,
            usage::{NodePolicy, RESPONSE_DOMAIN, Reply, ReportResult, SignedReply},
        };
        let batch: Batch = serde_json::from_slice(&body[..body.len() - 64]).unwrap();
        let kind = match &batch.body {
            ReportBody::EntitlementLookup { .. } => "lookup",
            ReportBody::Status { .. } => "status",
            ReportBody::Usage { .. } => "usage",
        };
        if let Some(hook) = self.on_request.as_mut() {
            hook(kind);
        }
        let result = match &batch.body {
            ReportBody::EntitlementLookup { accounts } => {
                self.order.push("lookup");
                self.lookup_batches.push(accounts.clone());
                if let Some(status) = self.fail_lookup {
                    return FakeResponse::Status(status);
                }
                ReportResult::Entitlements {
                    entitlements: self.entitlements(accounts, now),
                }
            }
            ReportBody::Status {
                resident_accounts,
                build,
                ..
            } => {
                self.order.push("status");
                self.status_builds.push(build.clone());
                self.last_status = Some(batch.clone());
                if let Some(status) = self.fail_status {
                    return FakeResponse::Status(status);
                }
                let mut entitlements = self.entitlements(resident_accounts, now);
                entitlements.retain(|entry| Some(entry.account) != self.omit_from_status);
                ReportResult::Status {
                    entitlements,
                    sync: Some(windshare_relay_access::usage::SyncWatermarks {
                        block_version: self.block_version,
                        revocation_seq: 0,
                    }),
                    policy: NodePolicy {
                        version: 1,
                        admission: windshare_relay_access::usage::Admission::Accepting,
                        anonymous: true,
                    },
                    acknowledged_seq: self.acknowledged_seq,
                }
            }
            ReportBody::Usage { seq, records } => {
                self.order.push("usage");
                self.seen_seqs.push(seq.get());
                if self.fail_usage {
                    return FakeResponse::Status(hyper::StatusCode::INTERNAL_SERVER_ERROR);
                }
                let digest: [u8; 32] = Sha256::digest(body).into();
                if seq.get() == self.acknowledged_seq && self.last_digest == Some(digest) {
                    ReportResult::UsageReceived {
                        acknowledged_seq: self.acknowledged_seq,
                    }
                } else if seq.get() == self.acknowledged_seq {
                    ReportResult::UsageConflict {
                        acknowledged_seq: self.acknowledged_seq,
                    }
                } else if seq.get() == self.acknowledged_seq + 1 {
                    for record in records {
                        self.used_bytes = self.used_bytes.saturating_add(record.bytes);
                        for interval in &record.priority_intervals {
                            *self.received_priority_ms.entry(record.account).or_default() +=
                                interval.duration_ms();
                        }
                    }
                    self.acknowledged_seq = seq.get();
                    self.last_digest = Some(digest);
                    if std::mem::take(&mut self.lose_receipt) {
                        return FakeResponse::Status(hyper::StatusCode::BAD_GATEWAY);
                    }
                    ReportResult::UsageReceived {
                        acknowledged_seq: self.acknowledged_seq,
                    }
                } else {
                    return FakeResponse::Status(hyper::StatusCode::INTERNAL_SERVER_ERROR);
                }
            }
        };
        let reply = Reply {
            request: batch.id,
            node: batch.node,
            issuer: self.generation.issuer,
            generation: self.generation.number,
            issued_at: now,
            result,
        };
        let signed = SignedReply {
            certificate: self.certificate.clone(),
            body: URL_SAFE_NO_PAD.encode(trust::sign(
                RESPONSE_DOMAIN,
                &serde_json::to_vec(&reply).unwrap(),
                &self.signing,
            )),
        };
        FakeResponse::Ok(serde_json::to_vec(&signed).unwrap())
    }
}

async fn spawn_fake_authority(
    state: Arc<Mutex<FakeAuthority>>,
) -> (String, tokio::task::JoinHandle<()>) {
    use http_body_util::{BodyExt, Full};
    use hyper::{Response, StatusCode, body::Bytes, server::conn::http1, service::service_fn};
    use hyper_util::rt::TokioIo;

    let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
    let url = format!("http://{}", listener.local_addr().unwrap());
    let task = tokio::spawn(async move {
        while let Ok((stream, _)) = listener.accept().await {
            let state = Arc::clone(&state);
            tokio::spawn(async move {
                let service = service_fn(move |request: hyper::Request<hyper::body::Incoming>| {
                    let state = Arc::clone(&state);
                    async move {
                        let bytes = request.into_body().collect().await.unwrap().to_bytes();
                        let now = crate::node::now().unsigned_abs();
                        let reply = state.lock().unwrap().handle(&bytes, now);
                        let response = match reply {
                            FakeResponse::Status(status) => Response::builder()
                                .status(status)
                                .body(Full::new(Bytes::new()))
                                .unwrap(),
                            FakeResponse::Ok(body) => Response::builder()
                                .status(StatusCode::OK)
                                .header("content-type", "application/json")
                                .body(Full::new(Bytes::from(body)))
                                .unwrap(),
                        };
                        Ok::<_, hyper::Error>(response)
                    }
                });
                let _ = http1::Builder::new()
                    .serve_connection(TokioIo::new(stream), service)
                    .await;
            });
        }
    });
    (url, task)
}

fn cycle_reporter(
    directory: &Path,
    authority: &FakeAuthority,
    url: String,
    build: Option<windshare_relay_access::build::NodeBuild>,
) -> (Reporter, Database, Attribution) {
    use crate::node::{
        Settings,
        access::{Policy, TrustedIssuer},
    };
    let issuer = authority.root.verifying_key().to_bytes();
    let relay = Endpoint::parse("ws://localhost:8787/v2/ws")
        .unwrap()
        .identity;
    let store = Database::open(&directory.join("cycle.db"), relay).unwrap();
    let settings = Settings {
        access: Policy {
            trusted_issuers: vec![TrustedIssuer {
                root: URL_SAFE_NO_PAD.encode(issuer),
                certificate: authority.certificate.clone(),
            }],
            ..Policy::default()
        },
        ..Settings::default()
    };
    let node = Runtime::new(settings, store.clone()).unwrap();
    let reporter = Reporter::new(
        node,
        store.clone(),
        Identity::generate().unwrap().key(),
        Authority {
            url,
            issuer: URL_SAFE_NO_PAD.encode(issuer),
        },
        build,
    )
    .unwrap();
    let attribution = Attribution::Account {
        issuer,
        account: [9; 16],
        credential: [10; 16],
    };
    (reporter, store, attribution)
}

#[tokio::test]
async fn report_cycle_submits_usage_before_refreshing_entitlements() {
    use windshare_relay_access::entitlement::{Allowance, Class};
    use windshare_relay_core::identifiers::ShareId;

    let now = crate::node::now().unsigned_abs();
    let state = Arc::new(Mutex::new(FakeAuthority::new(
        now,
        MICRO_USAGE_FLUSH_BYTES,
        false,
    )));
    let (url, server) = spawn_fake_authority(Arc::clone(&state)).await;
    let directory = tempfile::tempdir().unwrap();
    let expected_build = windshare_relay_access::build::NodeBuild::from_parts(
        Some("v0.1.7"),
        "0123456789abcdef0123456789abcdef01234567",
        false,
    )
    .unwrap();
    let (reporter, store, attribution) = {
        let authority = state.lock().unwrap();
        cycle_reporter(
            directory.path(),
            &authority,
            url,
            Some(expected_build.clone()),
        )
    };
    let issuer = reporter.authority.issuer().unwrap();
    store.sync_usage_cursor(issuer, 0).unwrap();
    let _resident = reporter
        .node
        .access
        .reserve(
            ShareId::new([7; 12]).unwrap(),
            attribution,
            crate::test_support::LOCAL_SOURCE,
        )
        .unwrap();
    reporter.node.usage.record(
        attribution,
        usize::try_from(MICRO_USAGE_FLUSH_BYTES).unwrap(),
        now,
    );

    let versions = crate::node::usage::sync::SyncSignals::default();
    let updates = versions.blocks.subscribe();
    reporter.run_report_cycle(&versions, now).await;
    server.abort();

    let (order, seen_seqs, reported_build) = {
        let authority = state.lock().unwrap();
        (
            authority.order.clone(),
            authority.seen_seqs.clone(),
            authority.last_status.as_ref().and_then(|batch| {
                if let ReportBody::Status { build, .. } = &batch.body {
                    build.clone()
                } else {
                    None
                }
            }),
        )
    };
    assert_eq!(order, vec!["usage", "status"]);
    assert_eq!(seen_seqs, vec![1]);
    assert_eq!(reported_build, Some(expected_build));
    assert_eq!(
        reporter.node.access.class(attribution, now),
        (Class::Lowest, Some(Allowance::Spent))
    );
    assert_eq!(
        updates.borrow().target,
        crate::node::usage::sync::SyncTarget::Enrolled(3)
    );
    let node = reporter.signing_key.verifying_key().to_bytes();
    assert_eq!(
        store.next_usage_batch(issuer, node).unwrap(),
        NextUsageBatch::Empty
    );
}

#[tokio::test]
async fn report_cycle_still_refreshes_status_when_usage_retry_fails() {
    use windshare_relay_access::entitlement::{Allowance, Class};
    use windshare_relay_core::identifiers::ShareId;

    let now = crate::node::now().unsigned_abs();
    let state = Arc::new(Mutex::new(FakeAuthority::new(
        now,
        2 * MICRO_USAGE_FLUSH_BYTES,
        true,
    )));
    let (url, server) = spawn_fake_authority(Arc::clone(&state)).await;
    let directory = tempfile::tempdir().unwrap();
    let (reporter, store, attribution) = {
        let authority = state.lock().unwrap();
        cycle_reporter(directory.path(), &authority, url, None)
    };
    let issuer = reporter.authority.issuer().unwrap();
    store.sync_usage_cursor(issuer, 0).unwrap();
    let _resident = reporter
        .node
        .access
        .reserve(
            ShareId::new([8; 12]).unwrap(),
            attribution,
            crate::test_support::LOCAL_SOURCE,
        )
        .unwrap();
    reporter.node.usage.record(
        attribution,
        usize::try_from(MICRO_USAGE_FLUSH_BYTES).unwrap(),
        now,
    );

    let versions = crate::node::usage::sync::SyncSignals::default();
    let updates = versions.blocks.subscribe();
    reporter.run_report_cycle(&versions, now).await;
    server.abort();

    let order = state.lock().unwrap().order.clone();
    assert_eq!(order, vec!["usage", "status"]);
    assert_eq!(
        reporter.node.access.class(attribution, now),
        (Class::Priority, Some(Allowance::Available))
    );
    assert_eq!(
        updates.borrow().target,
        crate::node::usage::sync::SyncTarget::Enrolled(3)
    );
    let node = reporter.signing_key.verifying_key().to_bytes();
    assert!(matches!(
        store.next_usage_batch(issuer, node).unwrap(),
        NextUsageBatch::Ready(_)
    ));
}

#[tokio::test]
async fn fresh_database_bootstraps_cursor_from_status_before_stamping_usage() {
    use windshare_relay_access::entitlement::{Allowance, Class};
    use windshare_relay_core::identifiers::ShareId;

    let now = crate::node::now().unsigned_abs();
    let mut authority = FakeAuthority::new(now, MICRO_USAGE_FLUSH_BYTES, false);
    authority.acknowledged_seq = 42;
    let state = Arc::new(Mutex::new(authority));
    let (url, server) = spawn_fake_authority(Arc::clone(&state)).await;
    let directory = tempfile::tempdir().unwrap();
    let (reporter, store, attribution) = {
        let authority = state.lock().unwrap();
        cycle_reporter(directory.path(), &authority, url, None)
    };
    let _resident = reporter
        .node
        .access
        .reserve(
            ShareId::new([11; 12]).unwrap(),
            attribution,
            crate::test_support::LOCAL_SOURCE,
        )
        .unwrap();
    reporter.node.usage.record(
        attribution,
        usize::try_from(MICRO_USAGE_FLUSH_BYTES).unwrap(),
        now,
    );

    let versions = crate::node::usage::sync::SyncSignals::default();
    reporter.run_report_cycle(&versions, now).await;
    server.abort();

    let guard = state.lock().unwrap();
    assert_eq!(guard.order, vec!["status", "usage", "status"]);
    assert_eq!(guard.seen_seqs, vec![43]);
    assert_eq!(guard.acknowledged_seq, 43);
    drop(guard);
    assert_eq!(
        reporter.node.access.class(attribution, now),
        (Class::Lowest, Some(Allowance::Spent))
    );
    let issuer = reporter.authority.issuer().unwrap();
    let node = reporter.signing_key.verifying_key().to_bytes();
    assert_eq!(
        store.next_usage_batch(issuer, node).unwrap(),
        NextUsageBatch::Empty
    );
}

#[tokio::test]
async fn shutdown_flushes_coalesced_micro_usage_without_waiting_for_threshold() {
    let now = crate::node::now().unsigned_abs();
    let directory = tempfile::tempdir().unwrap();
    let store = usage_store(&directory.path().join("shutdown.db"));
    let issuer = [1; 32];
    store.sync_usage_cursor(issuer, 0).unwrap();
    let reporter = Reporter::new(
        Runtime::default(),
        store.clone(),
        Identity::generate().unwrap().key(),
        Authority {
            url: "http://localhost".into(),
            issuer: URL_SAFE_NO_PAD.encode(issuer),
        },
        None,
    )
    .unwrap();
    let attribution = Attribution::Account {
        issuer,
        account: [2; 16],
        credential: [3; 16],
    };
    reporter.node.usage.record(attribution, 2048, now);
    reporter.shutdown().await.unwrap();

    let node = reporter.signing_key.verifying_key().to_bytes();
    let NextUsageBatch::Ready(pending) = store.next_usage_batch(issuer, node).unwrap() else {
        panic!("expected flushed usage batch");
    };
    assert_eq!(
        pending.batch.body,
        ReportBody::Usage {
            seq: NonZeroU64::new(1).unwrap(),
            records: vec![UsageRecord {
                priority_intervals: Vec::new(),
                account: [2; 16],
                day: now / DAY_SECONDS,
                bytes: 2048,
            }],
        }
    );
}

#[tokio::test]
async fn status_refresh_does_not_amplify_or_strip_build_on_authority_outage() {
    use hyper::StatusCode;
    use windshare_relay_access::build::NodeBuild;

    let build = NodeBuild::from_parts(
        Some("v0.2.0"),
        "0123456789abcdef0123456789abcdef01234567",
        false,
    )
    .unwrap();

    let now = crate::node::now().unsigned_abs();
    let mut fake = FakeAuthority::new(now, 100, false);
    fake.fail_status = Some(StatusCode::SERVICE_UNAVAILABLE);
    let state = Arc::new(Mutex::new(fake));
    let (url, server) = spawn_fake_authority(Arc::clone(&state)).await;
    let directory = tempfile::tempdir().unwrap();
    let (reporter, _store, _attribution) = {
        let authority = state.lock().unwrap();
        cycle_reporter(directory.path(), &authority, url, Some(build.clone()))
    };

    assert!(reporter.refresh().await.is_err());

    state.lock().unwrap().fail_status = None;
    reporter.refresh().await.unwrap();
    server.abort();
    assert_eq!(
        state.lock().unwrap().status_builds,
        vec![Some(build.clone()), Some(build)]
    );
}

#[test]
fn authority_validation_accepts_origin_spellings_and_rejects_non_origin_urls() {
    let issuer = URL_SAFE_NO_PAD.encode([1; 32]);
    for valid in [
        "https://api.example",
        "https://api.example/",
        "https://API.example:443/",
        "http://localhost",
        "http://127.0.0.1:8787/",
        "http://[::1]:8787/",
    ] {
        let authority = Authority {
            url: valid.into(),
            issuer: issuer.clone(),
        };
        assert!(
            authority.validate().is_ok(),
            "expected '{valid}' to be valid"
        );
    }

    for invalid in [
        "http://api.example",
        "http://[2001:db8::1]:8787",
        "http://[::ffff:127.0.0.1]:8787",
        "https:api.example",
        "https://foo.workers.dev",
        "https://api.example/v1",
        "https://api.example//",
        "https://api.example/.",
        "https://api.example:0",
        "https://api.example?a=1",
        "https://api.example?",
        "https://api.example#frag",
        "https://api.example#",
        "https://user@api.example",
        "https://@api.example",
        " https://api.example ",
        "https://api.example\n",
    ] {
        let authority = Authority {
            url: invalid.into(),
            issuer: issuer.clone(),
        };
        assert!(
            authority.validate().is_err(),
            "expected '{invalid}' to be rejected"
        );
    }
}
