use super::*;
use crate::node::usage::sync::{StatusSignal, SyncSignals, SyncTarget};
use crate::{
    Database, Endpoint,
    node::{
        Identity, Runtime, Settings,
        access::{Policy, TrustedIssuer},
        usage::{
            Authority, MICRO_USAGE_FLUSH_BYTES, Reporter,
            reporting::{FixedClock, ReportSchedule},
        },
    },
};
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use http_body_util::{BodyExt, Full};
use hyper::{Response, StatusCode, body::Bytes, server::conn::http1, service::service_fn};
use hyper_util::rt::TokioIo;
use std::{
    path::Path,
    sync::{Arc, Mutex},
};
use tokio::{sync::watch, time::Instant};
use windshare_relay_access::{
    Attribution,
    blocks::{self, BlockEntry, PAGE_ENTRIES, PageRequest, PageResult},
    entitlement::{DAY_SECONDS, ENTITLEMENT_LIFETIME, Entitlement},
    trust::{self, Generation},
    usage::{
        AccountEntitlement, Admission, Batch, NodePolicy, RESPONSE_DOMAIN, Reply, ReportBody,
        ReportResult, SignedReply,
    },
};
use windshare_relay_core::identifiers::ShareId;

#[path = "cursor_backoff_tests.rs"]
mod cursor;
#[path = "sync_tests.rs"]
mod sync_tests;

const NO_JITTER_USAGE: BackoffPolicy = BackoffPolicy {
    jitter_enabled: false,
    ..BackoffPolicy::FAST_RETRY
};

const NO_JITTER_STATUS: BackoffPolicy = BackoffPolicy {
    jitter_enabled: false,
    ..BackoffPolicy::STATUS_HEARTBEAT
};

#[test]
fn failure_class_maps_http_status_codes_precisely() {
    assert_eq!(
        FailureClass::classify_status(StatusCode::TOO_MANY_REQUESTS),
        FailureClass::RateLimited
    );
    assert_eq!(
        FailureClass::classify_status(StatusCode::UNAUTHORIZED),
        FailureClass::Unauthorized
    );
    assert_eq!(
        FailureClass::classify_status(StatusCode::FORBIDDEN),
        FailureClass::Unauthorized
    );
    for transient in [
        StatusCode::REQUEST_TIMEOUT,
        StatusCode::INTERNAL_SERVER_ERROR,
        StatusCode::BAD_GATEWAY,
        StatusCode::SERVICE_UNAVAILABLE,
        StatusCode::GATEWAY_TIMEOUT,
    ] {
        assert_eq!(
            FailureClass::classify_status(transient),
            FailureClass::Transient
        );
    }
    for rejected in [
        StatusCode::BAD_REQUEST,
        StatusCode::NOT_FOUND,
        StatusCode::PAYLOAD_TOO_LARGE,
        StatusCode::UNSUPPORTED_MEDIA_TYPE,
    ] {
        assert_eq!(
            FailureClass::classify_status(rejected),
            FailureClass::Rejected
        );
    }
}

#[test]
fn retry_after_parses_delta_seconds_and_http_dates() {
    assert_eq!(
        parse_retry_after("120", 1_000),
        Some(Duration::from_secs(120))
    );
    assert_eq!(
        parse_retry_after("  0 ", 1_000),
        Some(Duration::from_secs(0))
    );
    // Wed, 21 Oct 2015 07:28:00 GMT == 1_445_412_480
    assert_eq!(
        parse_retry_after("Wed, 21 Oct 2015 07:28:00 GMT", 1_445_412_400),
        Some(Duration::from_secs(80))
    );
    assert_eq!(
        parse_retry_after("Wed, 21 Oct 2015 07:28:00 GMT", 1_445_412_500),
        Some(Duration::from_secs(0))
    );
    assert_eq!(parse_retry_after("not-a-delay", 1_000), None);
}

#[test]
fn exponential_backoff_caps_honors_retry_after_and_applies_upward_jitter() {
    let mut fast = Backoff::new(NO_JITTER_USAGE);
    let transient_seq: Vec<_> = (0..7)
        .map(|_| fast.record_failure_with_jitter(FailureClass::Transient, None, 0))
        .collect();
    assert_eq!(
        transient_seq,
        vec![10, 20, 40, 80, 160, 300, 300]
            .into_iter()
            .map(Duration::from_secs)
            .collect::<Vec<_>>()
    );
    fast.reset();
    assert!(!fast.is_active());

    let rate_seq: Vec<_> = (0..7)
        .map(|_| fast.record_failure_with_jitter(FailureClass::RateLimited, None, 0))
        .collect();
    assert_eq!(
        rate_seq,
        vec![30, 60, 120, 240, 480, 900, 900]
            .into_iter()
            .map(Duration::from_secs)
            .collect::<Vec<_>>()
    );

    // Retry-After acts as a floor clamped to cap and never lowers the base delay.
    fast.reset();
    assert_eq!(
        fast.record_failure_with_jitter(FailureClass::RateLimited, Some(Duration::from_secs(5)), 0),
        Duration::from_secs(30)
    );
    fast.reset();
    assert_eq!(
        fast.record_failure_with_jitter(
            FailureClass::RateLimited,
            Some(Duration::from_secs(120)),
            0
        ),
        Duration::from_secs(120)
    );
    assert_eq!(
        fast.record_failure_with_jitter(
            FailureClass::RateLimited,
            Some(Duration::from_secs(99_999)),
            0
        ),
        Duration::from_mins(15)
    );

    // Upward jitter adds 0..=25% above the floor.
    fast.reset();
    assert_eq!(
        fast.record_failure_with_jitter(FailureClass::Transient, None, JITTER_BASIS_POINTS),
        Duration::from_millis(12_500)
    );
    assert_eq!(
        fast.record_failure_with_jitter(FailureClass::Transient, None, JITTER_BASIS_POINTS / 2),
        Duration::from_millis(22_500)
    );

    // Switching failure class keeps the attempt counter monotonic so alternating errors cannot storm.
    let mut status = Backoff::new(NO_JITTER_STATUS);
    assert_eq!(
        status.record_failure_with_jitter(FailureClass::Transient, None, 0),
        Duration::from_secs(60)
    );
    assert_eq!(
        status.record_failure_with_jitter(FailureClass::Unauthorized, None, 0),
        Duration::from_secs(120)
    );
    assert!(status.can_retry_on_recovery());
    assert_eq!(status.attempts(), 2);
}

#[derive(Clone)]
enum MockResponse {
    Ok,
    Conflict(u64),
    Error(StatusCode, Option<&'static str>),
}

type BlockPageHook = Box<dyn FnMut(u64, bool, &mut u64) + Send>;

struct MockAuthority {
    root: ed25519_dalek::SigningKey,
    signing: ed25519_dalek::SigningKey,
    generation: Generation,
    certificate: String,
    usage_response: MockResponse,
    status_response: MockResponse,
    block_response: MockResponse,
    block_version: u64,
    acknowledged_seq: u64,
    events: Vec<&'static str>,
    block_requests: Vec<(u64, Option<BlockEntry>)>,
    block_pages: Vec<Vec<BlockEntry>>,
    fail_second_page_remaining: usize,
    supersede_remaining: usize,
    block_times: Vec<Instant>,
    on_block_page_served: Option<BlockPageHook>,
    revocations: sync_tests::Revocations,
}

impl MockAuthority {
    fn new(now: u64) -> Self {
        let root = ed25519_dalek::SigningKey::from_bytes(&[31; 32]);
        let signing = ed25519_dalek::SigningKey::from_bytes(&[32; 32]);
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
            usage_response: MockResponse::Ok,
            status_response: MockResponse::Ok,
            block_response: MockResponse::Ok,
            block_version: 0,
            acknowledged_seq: 0,
            events: Vec::new(),
            block_requests: Vec::new(),
            block_pages: Vec::new(),
            fail_second_page_remaining: 0,
            supersede_remaining: 0,
            block_times: Vec::new(),
            on_block_page_served: None,
            revocations: sync_tests::Revocations::default(),
        }
    }

    fn sign_reply<T: serde::Serialize>(
        &self,
        domain: &[u8],
        request: [u8; 16],
        node: [u8; 32],
        now: u64,
        result: T,
    ) -> Vec<u8> {
        let reply = Reply {
            request,
            node,
            issuer: self.generation.issuer,
            generation: self.generation.number,
            issued_at: now,
            result,
        };
        let signed = SignedReply {
            certificate: self.certificate.clone(),
            body: URL_SAFE_NO_PAD.encode(trust::sign(
                domain,
                &serde_json::to_vec(&reply).unwrap(),
                &self.signing,
            )),
        };
        serde_json::to_vec(&signed).unwrap()
    }

    fn handle(
        &mut self,
        path: &str,
        body: &[u8],
        now: u64,
    ) -> (StatusCode, Option<&'static str>, Vec<u8>) {
        match path {
            "/v1/node/usage" => self.handle_usage(body, now),
            "/v1/node/revocations" => self.handle_revocations(body, now),
            "/v1/node/blocks" => self.handle_blocks(body, now),
            _ => (StatusCode::NOT_FOUND, None, Vec::new()),
        }
    }

    fn handle_usage(
        &mut self,
        body: &[u8],
        now: u64,
    ) -> (StatusCode, Option<&'static str>, Vec<u8>) {
        let batch: Batch = serde_json::from_slice(&body[..body.len() - 64]).unwrap();
        match &batch.body {
            ReportBody::EntitlementLookup { .. } => {
                panic!("unexpected entitlement lookup in scheduled report")
            }
            ReportBody::Usage { seq, .. } => {
                self.events.push("usage");
                match self.usage_response {
                    MockResponse::Error(status, retry_after) => {
                        return (status, retry_after, Vec::new());
                    }
                    MockResponse::Conflict(acknowledged_seq) => {
                        let payload = self.sign_reply(
                            RESPONSE_DOMAIN,
                            batch.id,
                            batch.node,
                            now,
                            ReportResult::UsageConflict { acknowledged_seq },
                        );
                        return (StatusCode::OK, None, payload);
                    }
                    MockResponse::Ok => {}
                }
                self.acknowledged_seq = seq.get();
                let payload = self.sign_reply(
                    RESPONSE_DOMAIN,
                    batch.id,
                    batch.node,
                    now,
                    ReportResult::UsageReceived {
                        acknowledged_seq: self.acknowledged_seq,
                    },
                );
                (StatusCode::OK, None, payload)
            }
            ReportBody::Status {
                resident_accounts, ..
            } => {
                self.events.push("status");
                if let MockResponse::Error(status, retry_after) = self.status_response {
                    return (status, retry_after, Vec::new());
                }
                let day = now / DAY_SECONDS;
                let entitlements = resident_accounts
                    .iter()
                    .map(|&account| AccountEntitlement {
                        account,
                        entitlement: Entitlement {
                            version: 1,
                            day,
                            valid_until: now
                                .saturating_add(ENTITLEMENT_LIFETIME)
                                .min((day + 1) * DAY_SECONDS),
                            remaining_bytes: MICRO_USAGE_FLUSH_BYTES,
                            remaining_priority_seconds: 600,
                        },
                    })
                    .collect();
                let payload = self.sign_reply(
                    RESPONSE_DOMAIN,
                    batch.id,
                    batch.node,
                    now,
                    ReportResult::Status {
                        entitlements,
                        sync: Some(windshare_relay_access::usage::SyncWatermarks {
                            block_version: self.block_version,
                            revocation_seq: 0,
                        }),
                        policy: NodePolicy {
                            version: 1,
                            admission: Admission::Accepting,
                            anonymous: true,
                        },
                        acknowledged_seq: self.acknowledged_seq,
                    },
                );
                (StatusCode::OK, None, payload)
            }
        }
    }

    fn handle_blocks(
        &mut self,
        body: &[u8],
        now: u64,
    ) -> (StatusCode, Option<&'static str>, Vec<u8>) {
        let request: PageRequest = serde_json::from_slice(&body[..body.len() - 64]).unwrap();
        self.events.push("blocks");
        self.block_times.push(Instant::now());
        if request.after.is_some() && self.supersede_remaining > 0 {
            self.supersede_remaining -= 1;
            self.block_version = request.version + 1;
        }
        self.block_requests.push((request.version, request.after));
        if let MockResponse::Error(status, retry_after) = self.block_response {
            return (status, retry_after, Vec::new());
        }
        if request.version < self.block_version {
            let payload = self.sign_reply(
                blocks::BLOCKS_RESPONSE_DOMAIN,
                request.id,
                request.node,
                now,
                PageResult::Superseded {
                    version: self.block_version,
                },
            );
            return (StatusCode::OK, None, payload);
        }
        let page_index = usize::from(request.after.is_some());
        if page_index == 1 && self.fail_second_page_remaining > 0 {
            self.fail_second_page_remaining -= 1;
            return (StatusCode::SERVICE_UNAVAILABLE, None, Vec::new());
        }
        let entries = self
            .block_pages
            .get(page_index)
            .cloned()
            .unwrap_or_default();
        let more = page_index + 1 < self.block_pages.len();
        if let Some(mut hook) = self.on_block_page_served.take() {
            hook(request.version, more, &mut self.block_version);
            self.on_block_page_served = Some(hook);
        }
        let payload = self.sign_reply(
            blocks::BLOCKS_RESPONSE_DOMAIN,
            request.id,
            request.node,
            now,
            PageResult::Page { entries, more },
        );
        (StatusCode::OK, None, payload)
    }
}

async fn spawn_mock_authority(
    state: Arc<Mutex<MockAuthority>>,
) -> (String, tokio::task::JoinHandle<()>) {
    let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
    let url = format!("http://{}", listener.local_addr().unwrap());
    let task = tokio::spawn(async move {
        while let Ok((stream, _)) = listener.accept().await {
            let state = Arc::clone(&state);
            tokio::spawn(async move {
                let service = service_fn(move |request: hyper::Request<hyper::body::Incoming>| {
                    let state = Arc::clone(&state);
                    async move {
                        let path = request.uri().path().to_owned();
                        let bytes = request.into_body().collect().await.unwrap().to_bytes();
                        let now = crate::node::now().unsigned_abs();
                        let (status, retry_after, payload) =
                            state.lock().unwrap().handle(&path, &bytes, now);
                        let mut builder = Response::builder().status(status);
                        if let Some(value) = retry_after {
                            builder = builder.header("retry-after", value);
                        }
                        if status.is_success() {
                            builder = builder.header("content-type", "application/json");
                        }
                        Ok::<_, hyper::Error>(
                            builder.body(Full::new(Bytes::from(payload))).unwrap(),
                        )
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

fn build_reporter(
    directory: &Path,
    authority: &MockAuthority,
    url: String,
) -> (Reporter, Database, Attribution) {
    let issuer = authority.root.verifying_key().to_bytes();
    let relay = Endpoint::parse("ws://localhost:8787/v2/ws")
        .unwrap()
        .identity;
    let store = Database::open(&directory.join("backoff.db"), relay).unwrap();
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
        None,
    )
    .unwrap();
    let attribution = Attribution::Account {
        issuer,
        account: [9; 16],
        credential: [10; 16],
    };
    (reporter, store, attribution)
}

struct ServerGuard(tokio::task::JoinHandle<()>);

impl Drop for ServerGuard {
    fn drop(&mut self) {
        self.0.abort();
    }
}

struct LiveGuard {
    _directory: tempfile::TempDir,
    _server: ServerGuard,
}

struct TestHarness {
    wall_now: u64,
    t0: Instant,
    issuer: [u8; 32],
    db_path: std::path::PathBuf,
    state: Arc<Mutex<MockAuthority>>,
    reporter: Reporter,
    store: Database,
    attribution: Attribution,
    guard: LiveGuard,
}

impl TestHarness {
    async fn start(mock: MockAuthority, seed_cursor: bool) -> Self {
        let wall_now = crate::node::now().unsigned_abs();
        let state = Arc::new(Mutex::new(mock));
        let (url, server) = spawn_mock_authority(Arc::clone(&state)).await;
        let directory = tempfile::tempdir().unwrap();
        let db_path = directory.path().join("backoff.db");
        let (reporter, store, attribution) = {
            let guard = state.lock().unwrap();
            build_reporter(directory.path(), &guard, url)
        };
        let issuer = reporter.authority.issuer().unwrap();
        if seed_cursor {
            store.sync_usage_cursor(issuer, 0).unwrap();
        }
        Self {
            wall_now,
            t0: Instant::now(),
            issuer,
            db_path,
            state,
            reporter,
            store,
            attribution,
            guard: LiveGuard {
                _directory: directory,
                _server: ServerGuard(server),
            },
        }
    }

    fn record_due(&self, offset_secs: u64) {
        self.reporter.node.usage.record(
            self.attribution,
            usize::try_from(MICRO_USAGE_FLUSH_BYTES).unwrap(),
            self.wall_now + offset_secs,
        );
    }

    fn schedule(&self) -> ReportSchedule {
        ReportSchedule::with_policies(self.t0, NO_JITTER_USAGE, NO_JITTER_STATUS)
    }

    async fn step(&self, schedule: &mut ReportSchedule, signals: &SyncSignals, offset_secs: u64) {
        self.reporter
            .step_reports(
                schedule,
                signals,
                &FixedClock::new(
                    self.t0 + Duration::from_secs(offset_secs),
                    self.wall_now + offset_secs,
                ),
            )
            .await;
    }

    fn at(&self, offset_secs: u64) -> Instant {
        self.t0 + Duration::from_secs(offset_secs)
    }
}

#[tokio::test]
async fn usage_only_failures_back_off_independently_then_resume_healthy_draining() {
    let mut mock = MockAuthority::new(crate::node::now().unsigned_abs());
    mock.usage_response = MockResponse::Error(StatusCode::INTERNAL_SERVER_ERROR, None);
    let harness = TestHarness::start(mock, true).await;
    let _resident = harness
        .reporter
        .node
        .access
        .reserve(
            ShareId::new([1; 12]).unwrap(),
            harness.attribution,
            crate::test_support::LOCAL_SOURCE,
        )
        .unwrap();
    harness.record_due(0);

    let signals = crate::node::usage::sync::SyncSignals::default();
    let mut schedule = harness.schedule();

    // t=0: usage fails (attempt 1 -> +10s), status succeeds (+60s) without resetting usage backoff.
    harness.step(&mut schedule, &signals, 0).await;
    assert_eq!(schedule.usage_attempts(), 1);
    assert_eq!(schedule.status_attempts(), 0);
    assert_eq!(schedule.next_usage(), Some(harness.at(10)));
    assert_eq!(schedule.next_status(), harness.at(60));

    // t=10s: attempt 2 -> +20s (t=30s); t=30s: attempt 3 -> +40s (t=70s).
    harness.step(&mut schedule, &signals, 10).await;
    assert_eq!(schedule.usage_attempts(), 2);
    assert_eq!(schedule.next_usage(), Some(harness.at(30)));
    harness.step(&mut schedule, &signals, 30).await;
    assert_eq!(schedule.usage_attempts(), 3);
    assert_eq!(schedule.next_usage(), Some(harness.at(70)));

    // t=60s: flush enqueues a 2nd batch and healthy status runs, but usage backoff stays at t=70s.
    harness.record_due(60);
    harness.step(&mut schedule, &signals, 60).await;
    assert_eq!(schedule.usage_attempts(), 3);
    assert_eq!(schedule.next_usage(), Some(harness.at(70)));

    // Recovery must clear the failure penalty without starting a busy loop.
    harness.state.lock().unwrap().usage_response = MockResponse::Ok;
    harness.step(&mut schedule, &signals, 70).await;
    assert_eq!(schedule.usage_attempts(), 0);
    let next = schedule.next_usage().unwrap();
    assert!(next > harness.at(70) && next < harness.at(70) + NO_JITTER_USAGE.transient_base);

    harness
        .step(&mut schedule, &signals, (next - harness.t0).as_secs())
        .await;
    assert_eq!(schedule.next_usage(), None);
    assert_eq!(harness.state.lock().unwrap().acknowledged_seq, 2);
}

#[tokio::test]
async fn rejected_usage_stays_backed_off_until_authority_cursor_advances() {
    let mut mock = MockAuthority::new(crate::node::now().unsigned_abs());
    mock.usage_response = MockResponse::Error(StatusCode::BAD_REQUEST, None);
    let harness = TestHarness::start(mock, true).await;
    harness.record_due(0);

    let signals = crate::node::usage::sync::SyncSignals::default();
    let mut schedule = harness.schedule();

    // 400 Rejected starts at 60s instead of 10s; attempt 2 backs off to +120s (t=180s).
    harness.step(&mut schedule, &signals, 0).await;
    assert_eq!(schedule.usage_attempts(), 1);
    assert_eq!(schedule.next_usage(), Some(harness.at(60)));
    harness.step(&mut schedule, &signals, 60).await;
    assert_eq!(schedule.usage_attempts(), 2);
    assert_eq!(schedule.next_usage(), Some(harness.at(180)));

    // t=120s: healthy status with unchanged cursor must not reset 400 rejection backoff.
    harness.step(&mut schedule, &signals, 120).await;
    assert_eq!(schedule.usage_attempts(), 2);
    assert_eq!(schedule.next_usage(), Some(harness.at(180)));

    // Advance authority cursor on the next status refresh -> wakes usage backoff immediately.
    harness.state.lock().unwrap().acknowledged_seq = 5;
    harness.step(&mut schedule, &signals, 180).await;
    assert_eq!(schedule.usage_attempts(), 0);
    assert_eq!(schedule.next_usage(), Some(harness.at(180)));
}

#[tokio::test]
async fn rate_limited_and_unauthorized_back_off_and_cross_wake_on_recovery() {
    let mut mock = MockAuthority::new(crate::node::now().unsigned_abs());
    mock.usage_response = MockResponse::Error(StatusCode::TOO_MANY_REQUESTS, Some("120"));
    mock.status_response = MockResponse::Error(StatusCode::TOO_MANY_REQUESTS, Some("120"));
    let harness = TestHarness::start(mock, true).await;
    harness.record_due(0);

    let signals = crate::node::usage::sync::SyncSignals::default();
    let rx = signals.blocks.subscribe();
    let mut schedule = harness.schedule();

    // 429 with Retry-After: 120 lifts both usage (base 30s) and status (base 60s) to 120s.
    harness.step(&mut schedule, &signals, 0).await;
    assert_eq!(schedule.next_usage(), Some(harness.at(120)));
    assert_eq!(schedule.next_status(), harness.at(120));

    // Switch to 403 Unauthorized: attempt 2 doubles client_error_base (60s -> 120s).
    {
        let mut guard = harness.state.lock().unwrap();
        guard.usage_response = MockResponse::Error(StatusCode::FORBIDDEN, None);
        guard.status_response = MockResponse::Error(StatusCode::FORBIDDEN, None);
    }
    harness.step(&mut schedule, &signals, 120).await;
    assert_eq!(schedule.usage_attempts(), 2);
    assert_eq!(schedule.status_attempts(), 2);
    assert_eq!(schedule.next_usage(), Some(harness.at(240)));
    assert_eq!(schedule.next_status(), harness.at(240));

    // Recover authority at t=240s: usage succeeds first, status runs right after and publishes recovery.
    {
        let mut guard = harness.state.lock().unwrap();
        guard.usage_response = MockResponse::Ok;
        guard.status_response = MockResponse::Ok;
        guard.block_version = 4;
    }
    harness.step(&mut schedule, &signals, 240).await;
    assert_eq!(schedule.usage_attempts(), 0);
    assert_eq!(schedule.status_attempts(), 0);
    assert_eq!(schedule.next_usage(), None);
    assert_eq!(
        *rx.borrow(),
        StatusSignal {
            target: SyncTarget::Enrolled(4),
            authority_recoveries: 1,
        }
    );

    // Also verify status-first recovery resets a backed-off usage timer to run immediately.
    {
        let mut guard = harness.state.lock().unwrap();
        guard.usage_response = MockResponse::Error(StatusCode::SERVICE_UNAVAILABLE, None);
        guard.status_response = MockResponse::Error(StatusCode::SERVICE_UNAVAILABLE, None);
    }
    harness.record_due(300);
    harness.step(&mut schedule, &signals, 300).await;
    harness.step(&mut schedule, &signals, 310).await;
    harness.step(&mut schedule, &signals, 330).await;
    assert_eq!(schedule.next_usage(), Some(harness.at(370)));
    assert_eq!(schedule.next_status(), harness.at(360));

    // At t=360s authority is healthy again: status recovers first and pulls usage from t=370s to t=360s.
    {
        let mut guard = harness.state.lock().unwrap();
        guard.usage_response = MockResponse::Ok;
        guard.status_response = MockResponse::Ok;
    }
    harness.step(&mut schedule, &signals, 360).await;
    assert_eq!(schedule.status_attempts(), 0);
    assert_eq!(schedule.usage_attempts(), 0);
    assert_eq!(schedule.next_usage(), Some(harness.at(360)));
    assert_eq!(rx.borrow().authority_recoveries, 2);

    // Immediate next step at t=360s delivers the queued batch.
    harness.step(&mut schedule, &signals, 360).await;
    assert_eq!(schedule.next_usage(), None);
    assert_eq!(harness.state.lock().unwrap().acknowledged_seq, 2);
}

#[tokio::test]
async fn failed_cursor_bootstrap_backs_off_status_and_resumes_usage_once_bootstrapped() {
    let mut mock = MockAuthority::new(crate::node::now().unsigned_abs());
    mock.status_response = MockResponse::Error(StatusCode::SERVICE_UNAVAILABLE, None);
    mock.acknowledged_seq = 12;
    let harness = TestHarness::start(mock, false).await;
    harness.record_due(0);

    let signals = crate::node::usage::sync::SyncSignals::default();
    let mut schedule = harness.schedule();

    // Fresh DB without cursor: bootstrap Status fails -> backs off 60s and pauses usage retries.
    harness.step(&mut schedule, &signals, 0).await;
    assert_eq!(schedule.status_attempts(), 1);
    assert_eq!(schedule.next_status(), harness.at(60));
    assert_eq!(schedule.next_usage(), None);
    assert_eq!(harness.state.lock().unwrap().events, vec!["status"]);
    assert!(!harness.store.has_usage_cursor(harness.issuer).unwrap());

    // Authority recovers at t=60s: bootstrap succeeds, stamps seq=13, submits usage, refreshes status.
    harness.state.lock().unwrap().status_response = MockResponse::Ok;
    harness.step(&mut schedule, &signals, 60).await;
    assert_eq!(schedule.status_attempts(), 0);
    assert_eq!(schedule.next_usage(), None);
    assert_eq!(harness.state.lock().unwrap().acknowledged_seq, 13);
    assert_eq!(
        harness.state.lock().unwrap().events,
        vec!["status", "status", "usage", "status"]
    );
}

fn fast_sync_policy(base: Duration, long: Duration) -> BackoffPolicy {
    BackoffPolicy {
        transient_base: base,
        rate_limited_base: base,
        client_error_base: long,
        transient_max: long,
        long_max: long,
        jitter_enabled: false,
    }
}

async fn wait_until(mut predicate: impl FnMut() -> bool) {
    tokio::time::timeout(Duration::from_secs(2), async {
        while !predicate() {
            tokio::time::sleep(Duration::from_millis(5)).await;
        }
    })
    .await
    .unwrap();
}

#[tokio::test]
async fn block_sync_backs_off_page_retry_without_restarting_and_wakes_on_recovery() {
    let mut mock = MockAuthority::new(crate::node::now().unsigned_abs());
    let page1: Vec<_> = (0..PAGE_ENTRIES)
        .map(|index| {
            let mut id = [0u8; 16];
            id[..2].copy_from_slice(&u16::try_from(index).unwrap().to_be_bytes());
            BlockEntry::Account(id)
        })
        .collect();
    mock.block_version = 2;
    mock.block_pages = vec![page1, vec![BlockEntry::Share([77; 12])]];
    mock.fail_second_page_remaining = 1;

    let harness = TestHarness::start(mock, false).await;
    let node = harness.reporter.node.clone();
    let state = Arc::clone(&harness.state);
    let issuer = harness.issuer;
    let reporter = harness.reporter;
    let _guard = harness.guard;
    let (signals, updates) = watch::channel(StatusSignal {
        target: SyncTarget::Enrolled(2),
        authority_recoveries: 0,
    });

    // Long 5s backoff proves recovery signal wakes immediately instead of sleeping 5s.
    let policy = fast_sync_policy(Duration::from_secs(5), Duration::from_secs(10));
    let sync = tokio::spawn(async move {
        reporter.sync_blocks(updates, policy).await;
    });

    wait_until(|| state.lock().unwrap().block_requests.len() >= 2).await;

    // Signal authority recovery -> wakes retry_page immediately to finish page 2.
    signals
        .send(StatusSignal {
            target: SyncTarget::Enrolled(2),
            authority_recoveries: 1,
        })
        .unwrap();
    wait_until(|| node.access.block_version(issuer) == 2).await;
    drop(signals);
    tokio::time::timeout(Duration::from_secs(2), sync)
        .await
        .unwrap()
        .unwrap();

    let requests = state.lock().unwrap().block_requests.clone();
    // Exactly 3 requests: page 1 (after=None), failed page 2 (after=Some), recovered page 2 (after=Some).
    assert_eq!(requests.len(), 3);
    assert!(requests[0].1.is_none());
    assert!(requests[1].1.is_some());
    assert_eq!(requests[1], requests[2]);
}

#[tokio::test]
async fn retired_node_stops_polling_blocks_on_403_and_resumes_when_reenrolled() {
    let mut mock = MockAuthority::new(crate::node::now().unsigned_abs());
    mock.block_version = 3;
    mock.block_response = MockResponse::Error(StatusCode::FORBIDDEN, None);
    let harness = TestHarness::start(mock, false).await;
    let node = harness.reporter.node.clone();
    let state = Arc::clone(&harness.state);
    let issuer = harness.issuer;
    let reporter = harness.reporter;
    let _guard = harness.guard;
    let (signals, updates) = watch::channel(StatusSignal {
        target: SyncTarget::Enrolled(3),
        authority_recoveries: 0,
    });

    let policy = fast_sync_policy(Duration::from_secs(5), Duration::from_secs(5));
    let sync = tokio::spawn(async move {
        reporter.sync_blocks(updates, policy).await;
    });

    wait_until(|| !state.lock().unwrap().block_requests.is_empty()).await;

    // Status observes node retirement -> cancels polling without retrying 403.
    signals
        .send(StatusSignal {
            target: SyncTarget::Retired,
            authority_recoveries: 0,
        })
        .unwrap();
    tokio::time::sleep(Duration::from_millis(30)).await;
    assert_eq!(state.lock().unwrap().block_requests.len(), 1);

    // Re-enroll node and advertise the same version -> wakes immediately.
    {
        let mut guard = state.lock().unwrap();
        guard.block_response = MockResponse::Ok;
        guard.block_version = 3;
        guard.block_pages = vec![vec![BlockEntry::Share([88; 12])]];
    }
    signals
        .send(StatusSignal {
            target: SyncTarget::Enrolled(3),
            authority_recoveries: 0,
        })
        .unwrap();
    wait_until(|| node.access.block_version(issuer) == 3).await;
    drop(signals);
    tokio::time::timeout(Duration::from_secs(2), sync)
        .await
        .unwrap()
        .unwrap();

    assert_eq!(state.lock().unwrap().block_requests.len(), 2);
}

#[tokio::test]
async fn block_sync_picks_up_new_target_when_authority_recovers() {
    let mut mock = MockAuthority::new(crate::node::now().unsigned_abs());
    mock.block_version = 3;
    mock.block_response = MockResponse::Error(StatusCode::SERVICE_UNAVAILABLE, None);
    let harness = TestHarness::start(mock, false).await;
    let node = harness.reporter.node.clone();
    let state = Arc::clone(&harness.state);
    let issuer = harness.issuer;
    let reporter = harness.reporter;
    let _guard = harness.guard;
    let (signals, updates) = watch::channel(StatusSignal {
        target: SyncTarget::Enrolled(3),
        authority_recoveries: 0,
    });

    let policy = fast_sync_policy(Duration::from_secs(5), Duration::from_secs(5));
    let sync = tokio::spawn(async move {
        reporter.sync_blocks(updates, policy).await;
    });

    wait_until(|| !state.lock().unwrap().block_requests.is_empty()).await;

    // Authority comes back with version 4 while version 3 is sleeping in 5s backoff.
    {
        let mut guard = state.lock().unwrap();
        guard.block_response = MockResponse::Ok;
        guard.block_version = 4;
        guard.block_pages = vec![vec![BlockEntry::Share([99; 12])]];
    }
    signals
        .send(StatusSignal {
            target: SyncTarget::Enrolled(4),
            authority_recoveries: 1,
        })
        .unwrap();
    wait_until(|| node.access.block_version(issuer) == 4).await;
    drop(signals);
    tokio::time::timeout(Duration::from_secs(2), sync)
        .await
        .unwrap()
        .unwrap();

    let requests = state.lock().unwrap().block_requests.clone();
    assert_eq!(requests, vec![(3, None), (4, None)]);
}
