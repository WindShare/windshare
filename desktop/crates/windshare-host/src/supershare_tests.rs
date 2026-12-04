use crate::{
    COMMAND_QUEUE_CAPACITY, Connection, Controller, Model, RedemptionStatus, Shared, Snapshot,
    SuperSharePlan, SuperShareRedemption, request::Command,
};
use std::{
    cell::RefCell,
    collections::BTreeMap,
    fmt,
    sync::{
        Arc, Barrier, Mutex, Once,
        atomic::{AtomicBool, AtomicU64, Ordering},
        mpsc,
    },
    thread,
};

#[derive(Clone, Debug)]
pub struct CapturedEvent {
    pub level: tracing::Level,
    pub fields: BTreeMap<String, String>,
}

struct FieldVisitor(BTreeMap<String, String>);

impl tracing::field::Visit for FieldVisitor {
    fn record_str(&mut self, field: &tracing::field::Field, value: &str) {
        self.0.insert(field.name().to_owned(), value.to_owned());
    }

    fn record_bool(&mut self, field: &tracing::field::Field, value: bool) {
        self.0.insert(field.name().to_owned(), value.to_string());
    }

    fn record_debug(&mut self, field: &tracing::field::Field, value: &dyn fmt::Debug) {
        self.0.insert(field.name().to_owned(), format!("{value:?}"));
    }
}

thread_local! {
    static CAPTURED_EVENTS: RefCell<Option<Vec<CapturedEvent>>> = const { RefCell::new(None) };
}

struct ThreadLocalCapture;

impl tracing::Subscriber for ThreadLocalCapture {
    fn enabled(&self, _metadata: &tracing::Metadata<'_>) -> bool {
        true
    }

    fn new_span(&self, _span: &tracing::span::Attributes<'_>) -> tracing::span::Id {
        tracing::span::Id::from_u64(1)
    }

    fn record(&self, _span: &tracing::span::Id, _values: &tracing::span::Record<'_>) {}

    fn record_follows_from(&self, _span: &tracing::span::Id, _follows: &tracing::span::Id) {}

    fn event(&self, event: &tracing::Event<'_>) {
        CAPTURED_EVENTS.with(|slot| {
            let mut slot = slot.borrow_mut();
            let Some(events) = slot.as_mut() else {
                return;
            };
            let mut visitor = FieldVisitor(BTreeMap::new());
            event.record(&mut visitor);
            events.push(CapturedEvent {
                level: *event.metadata().level(),
                fields: visitor.0,
            });
        });
    }

    fn enter(&self, _span: &tracing::span::Id) {}

    fn exit(&self, _span: &tracing::span::Id) {}
}

struct CaptureGuard;

impl Drop for CaptureGuard {
    fn drop(&mut self) {
        CAPTURED_EVENTS.with(|slot| {
            *slot.borrow_mut() = None;
        });
    }
}

pub fn capture_events(run: impl FnOnce()) -> Vec<CapturedEvent> {
    // Install one process-wide subscriber so concurrent test threads cannot cache
    // `Interest::never()` on tracing callsites before capture starts.
    static INSTALL: Once = Once::new();
    INSTALL.call_once(|| {
        let _ = tracing::subscriber::set_global_default(ThreadLocalCapture);
    });
    tracing::callsite::rebuild_interest_cache();
    CAPTURED_EVENTS.with(|slot| {
        *slot.borrow_mut() = Some(Vec::new());
    });
    let _guard = CaptureGuard;
    run();
    CAPTURED_EVENTS.with(|slot| slot.borrow_mut().take().unwrap_or_default())
}

pub fn assert_no_secrets(events: &[CapturedEvent], code: &str, key: &str) {
    for event in events {
        for value in event.fields.values() {
            assert!(!value.contains(code), "log leaked code: {event:?}");
            assert!(!value.contains(key), "log leaked key: {event:?}");
        }
    }
}

pub fn test_controller() -> (Controller, mpsc::Receiver<Command>) {
    let (updates, receiver_updates) = async_channel::bounded(1);
    let model = Model {
        session_id: Some("session-1".into()),
        ..Model::default()
    };
    let shared = Arc::new(Shared {
        model: Mutex::new(Arc::new(model)),
        endpoint: Mutex::new(None),
        closing: AtomicBool::new(false),
        account_view_visible: AtomicBool::new(false),
        updates,
        wake: polling::Poller::new().unwrap(),
    });
    let (commands, receiver) = mpsc::sync_channel(COMMAND_QUEUE_CAPACITY);
    let controller = Controller {
        shared,
        commands,
        sequence: Arc::new(AtomicU64::new(0)),
        worker: Arc::new(Mutex::new(None)),
        updates: receiver_updates,
    };
    (controller, receiver)
}

fn has_queue_warn(events: &[CapturedEvent], reason: &str) -> bool {
    events.iter().any(|event| {
        event.level == tracing::Level::WARN
            && event.fields.get("event").map(String::as_str)
                == Some("desktop.supershare_redeem_queue_failed")
            && event.fields.get("reason").map(String::as_str) == Some(reason)
    })
}

#[test]
fn redeem_logs_sanitized_enqueue_failures_and_distinguishes_already_pending() {
    const CODE: &str = "WS-PRIVATE-TEST-CODE";
    const KEY: &str = "0123456789abcdef0123456789abcdef";

    // Pending duplicate submission is an expected guard, logged at debug rather than warn.
    let (controller, _receiver) = test_controller();
    let mut first_id = None;
    let events = capture_events(|| {
        first_id = controller.redeem_supershare_code(CODE.into(), KEY.into());
        assert!(first_id.is_some());
        assert!(controller.updates.try_recv().is_ok());
        assert!(controller.updates.try_recv().is_err());
        assert!(
            controller
                .redeem_supershare_code(CODE.into(), KEY.into())
                .is_none()
        );
        assert!(controller.updates.try_recv().is_err());
    });
    let first_id = first_id.unwrap();
    assert_eq!(controller.sequence.load(Ordering::Relaxed), 1);
    assert_no_secrets(&events, CODE, KEY);
    assert!(events.iter().any(|event| {
        event.level == tracing::Level::DEBUG
            && event.fields.get("event").map(String::as_str)
                == Some("desktop.supershare_redeem_ignored")
            && event.fields.get("reason").map(String::as_str) == Some("already_pending")
            && event.fields.get("pending_operation_id").map(String::as_str)
                == Some(first_id.as_str())
            && !event.fields.contains_key("operation_id")
    }));

    let (closed_controller, _receiver) = test_controller();
    closed_controller
        .shared
        .update(|draft| draft.set_connection(Connection::Closed(Ok(()))));
    let events = capture_events(|| {
        assert!(
            closed_controller
                .redeem_supershare_code(CODE.into(), KEY.into())
                .is_none()
        );
    });
    assert_eq!(closed_controller.sequence.load(Ordering::Relaxed), 0);
    assert_no_secrets(&events, CODE, KEY);
    assert!(has_queue_warn(&events, "connection_closed"));
    assert!(
        events
            .iter()
            .all(|event| !event.fields.contains_key("operation_id"))
    );

    let (full_controller, _receiver) = test_controller();
    for _ in 0..COMMAND_QUEUE_CAPACITY {
        full_controller.refresh_preferences();
    }
    let events = capture_events(|| {
        assert!(
            full_controller
                .redeem_supershare_code(CODE.into(), KEY.into())
                .is_none()
        );
    });
    assert_no_secrets(&events, CODE, KEY);
    assert!(has_queue_warn(&events, "queue_full"));

    let (disconnected_controller, receiver) = test_controller();
    drop(receiver);
    let events = capture_events(|| {
        assert!(
            disconnected_controller
                .redeem_supershare_code(CODE.into(), KEY.into())
                .is_none()
        );
    });
    assert_no_secrets(&events, CODE, KEY);
    assert!(has_queue_warn(&events, "channel_closed"));
}

#[test]
fn redeem_allocates_strictly_increasing_ids_in_queue_order_under_concurrency() {
    const WORKERS: usize = 4;
    const ATTEMPTS_PER_WORKER: usize = 64;

    let (controller, receiver) = test_controller();
    let start = Arc::new(Barrier::new(WORKERS + 1));
    let consumer_shared = Arc::clone(&controller.shared);
    let consumer = thread::spawn(move || {
        let mut last_seq = 0_u64;
        let mut processed = 0_usize;
        while let Ok(command) = receiver.recv() {
            let Command::RedeemSupershareCode { operation_id, .. } = command else {
                panic!("unexpected command queued during redemption test");
            };
            let seq: u64 = operation_id
                .strip_prefix("supershare:")
                .expect("supershare operation prefix")
                .parse()
                .expect("numeric operation sequence");
            assert!(
                seq > last_seq,
                "enqueued operation_id regressed: {seq} <= {last_seq}"
            );
            last_seq = seq;
            processed += 1;
            consumer_shared.update(|draft| {
                draft.write().supershare_request.fail(&operation_id);
            });
        }
        processed
    });

    let mut handles = Vec::with_capacity(WORKERS);
    for _ in 0..WORKERS {
        let worker_controller = controller.clone();
        let barrier = Arc::clone(&start);
        handles.push(thread::spawn(move || {
            barrier.wait();
            let mut accepted = 0_usize;
            for _ in 0..ATTEMPTS_PER_WORKER {
                if worker_controller
                    .redeem_supershare_code("WS-TEST-CODE".into(), "0".repeat(32))
                    .is_some()
                {
                    accepted += 1;
                }
                thread::yield_now();
            }
            accepted
        }));
    }

    start.wait();
    let submitted: usize = handles.into_iter().map(|h| h.join().unwrap()).sum();
    drop(controller);
    let processed = consumer.join().unwrap();
    assert!(submitted > 0);
    assert_eq!(processed, submitted);
}

#[test]
fn redemption_wire_contract_covers_all_statuses_and_rejects_illegal_payloads() {
    let valid_cases = [
        (
            "running",
            serde_json::json!({ "operation_id": "supershare:1", "state": "running" }),
            RedemptionStatus::Running,
        ),
        (
            "succeeded_month",
            serde_json::json!({
                "operation_id": "supershare:1",
                "state": "succeeded",
                "plan": "month"
            }),
            RedemptionStatus::Succeeded {
                plan: SuperSharePlan::Month,
            },
        ),
        (
            "succeeded_long_term",
            serde_json::json!({
                "operation_id": "supershare:1",
                "state": "succeeded",
                "plan": "long_term"
            }),
            RedemptionStatus::Succeeded {
                plan: SuperSharePlan::LongTerm,
            },
        ),
        (
            "invalid",
            serde_json::json!({ "operation_id": "supershare:1", "state": "invalid" }),
            RedemptionStatus::Invalid,
        ),
        (
            "rate_limited_with_retry_after",
            serde_json::json!({
                "operation_id": "supershare:1",
                "state": "rate_limited",
                "retry_after_seconds": 19
            }),
            RedemptionStatus::RateLimited {
                retry_after_seconds: 19,
            },
        ),
        (
            // Go omits retry_after_seconds via `omitempty` when RetryAfterSeconds == 0.
            "rate_limited_without_retry_after",
            serde_json::json!({ "operation_id": "supershare:1", "state": "rate_limited" }),
            RedemptionStatus::RateLimited {
                retry_after_seconds: 0,
            },
        ),
        (
            "unavailable",
            serde_json::json!({ "operation_id": "supershare:1", "state": "unavailable" }),
            RedemptionStatus::Unavailable,
        ),
    ];

    for (label, payload, expected) in valid_cases {
        let receipt: SuperShareRedemption = serde_json::from_value(payload.clone())
            .unwrap_or_else(|error| panic!("{label}: failed to deserialize {payload}: {error}"));
        assert_eq!(receipt.operation_id, "supershare:1", "{label}");
        assert_eq!(receipt.status, expected, "{label}");

        let snapshot: Snapshot = serde_json::from_value(serde_json::json!({
            "session_id": "session-1",
            "revision": 1,
            "shares": [],
            "supershare_redemption": payload,
        }))
        .unwrap_or_else(|error| panic!("{label}: failed to deserialize snapshot: {error}"));
        assert_eq!(snapshot.supershare_redemption, Some(receipt), "{label}");
    }

    for invalid in [
        serde_json::json!({ "operation_id": "supershare:1", "state": "succeeded" }),
        serde_json::json!({
            "operation_id": "supershare:1",
            "state": "succeeded",
            "plan": "enterprise"
        }),
        serde_json::json!({ "operation_id": "supershare:1", "state": "unknown" }),
        serde_json::json!({ "state": "running" }),
    ] {
        assert!(
            serde_json::from_value::<SuperShareRedemption>(invalid.clone()).is_err(),
            "accepted illegal redemption payload: {invalid}"
        );
    }
}
