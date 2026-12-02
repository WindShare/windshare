use crate::{COMMAND_QUEUE_CAPACITY, Connection, Controller, Model, Shared, request::Command};
use std::{
    cell::RefCell,
    collections::BTreeMap,
    fmt,
    sync::{
        Arc, Mutex, Once,
        atomic::{AtomicBool, AtomicU64},
        mpsc,
    },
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
    let events = capture_events(|| {
        assert!(
            controller
                .redeem_supershare_code(CODE.into(), KEY.into())
                .is_some()
        );
        assert!(
            controller
                .redeem_supershare_code(CODE.into(), KEY.into())
                .is_none()
        );
    });
    assert_no_secrets(&events, CODE, KEY);
    assert!(events.iter().any(|event| {
        event.level == tracing::Level::DEBUG
            && event.fields.get("event").map(String::as_str)
                == Some("desktop.supershare_redeem_ignored")
            && event.fields.get("reason").map(String::as_str) == Some("already_pending")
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
    assert_no_secrets(&events, CODE, KEY);
    assert!(has_queue_warn(&events, "connection_closed"));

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
