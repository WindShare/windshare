use super::{
    Instance, MILLIS_PER_SECOND, NetworkAuthority, now_seconds, routes,
    storage::{self, Database},
};
use crate::{
    Fault,
    monitoring::{MINUTE, Outcome, Range},
};
use anyhow::Result;
use serde_json::{Value, json};
use std::rc::Rc;
use wasm_bindgen::prelude::wasm_bindgen;

const RETRY_MS: u32 = 5_000;
const MAX_ATTEMPTS: u8 = 2;

// Workers returns object timer handles, incompatible with worker::Delay.
#[wasm_bindgen]
extern "C" {
    #[wasm_bindgen(js_namespace = scheduler, js_name = wait)]
    fn wait_ms(delay: u32) -> js_sys::Promise;
}

pub(super) struct Query {
    pub range: Option<String>,
    pub node: Option<String>,
    pub start: Option<String>,
}

impl NetworkAuthority {
    pub(super) fn record_history(&self, now: u64, outcome: Outcome) {
        let Some(start) = self.instance.history.borrow_mut().record(now, outcome) else {
            return;
        };
        let state = Rc::clone(&self.state);
        let instance = Rc::clone(&self.instance);
        // Keep all monitoring work outside the request transaction and the
        // directory mirror's durable alarm. Eviction can lose an open batch.
        self.state.wait_until(async move {
            if !wait_until(start + MINUTE).await || !instance.flush(&state, start).await {
                return;
            }
            instance.observe_idle(&state);
        });
    }
}

async fn wait_until(end: u64) -> bool {
    let deadline = end * MILLIS_PER_SECOND;
    loop {
        let delay = deadline.saturating_sub(worker::Date::now().as_millis());
        if delay == 0 {
            return true;
        }
        if js_sys::futures::JsFuture::from(wait_ms(u32::try_from(delay).unwrap_or(u32::MAX)))
            .await
            .is_err()
        {
            tracing::warn!(event = "monitor_timer_failed", end);
            return false;
        }
    }
}

impl Instance {
    // A single bounded follow-up prevents immediate hibernation after the
    // last heartbeat. Healthy traffic moves the deadline without extra I/O.
    fn observe_idle(self: &Rc<Self>, state: &Rc<worker::State>) {
        let Some(end) = self.history.borrow().next_idle_checkpoint() else {
            return;
        };
        if self.observing_idle.replace(true) {
            return;
        }
        let instance = Rc::clone(self);
        let owner = Rc::clone(state);
        // Workers limits eviction protection per waitUntil promise, so each
        // wait owns only the next checkpoint, never the entire observation.
        state.wait_until(async move {
            let ready = wait_until(end).await;
            instance.observing_idle.set(false);
            if !ready {
                return;
            }
            if instance.history.borrow().next_idle_checkpoint() == Some(end) {
                tracing::debug!(event = "monitor_idle_checkpoint", end);
                if !instance.flush(&owner, end - MINUTE).await {
                    return;
                }
            }
            instance.observe_idle(&owner);
        });
    }

    async fn flush(self: &Rc<Self>, state: &worker::State, start: u64) -> bool {
        for attempt in 1..=MAX_ATTEMPTS {
            let pending = Rc::clone(self);
            let mut database = Database::new(state);
            let result = storage::transaction(state, move || {
                pending.history.borrow().persist(&mut database, start)
            });
            match result {
                Ok(count) => {
                    self.history.borrow_mut().committed(start);
                    tracing::debug!(event = "monitor_minutes_committed", start, attempt, count);
                    return true;
                }
                Err(error) => {
                    tracing::warn!(event = "monitor_minute_failed", start, attempt, %error);
                    if attempt < MAX_ATTEMPTS
                        && js_sys::futures::JsFuture::from(wait_ms(RETRY_MS))
                            .await
                            .is_err()
                    {
                        break;
                    }
                }
            }
        }
        tracing::warn!(event = "monitor_flush_deferred", start);
        false
    }

    pub(super) fn history_report(&self, store: &Database, query: &Query) -> Result<Value> {
        let range = match query.range.as_deref() {
            Some("hours") => Range::Hours,
            Some("days") => Range::Days,
            _ => return Err(Fault::Invalid.into()),
        };
        let now = now_seconds();
        let node = match (query.node.as_deref(), query.start.as_deref()) {
            (None, Some(start)) => {
                let start = start.parse().map_err(|_| Fault::Invalid)?;
                let nodes = self.history.borrow().compare(store, now, range, start)?;
                return Ok(json!({ "nodes": nodes }));
            }
            (Some(key), None) => Some(routes::node_key(key)?),
            (None, None) => None,
            (Some(_), Some(_)) => return Err(Fault::Invalid.into()),
        };
        let report = self
            .history
            .borrow()
            .report(store, now, range, node.as_ref())?;
        let usage = if node.is_none() && matches!(range, Range::Days) {
            crate::usage::daily::history(store, now)
                .inspect_err(|error| {
                    tracing::warn!(event = "relay_usage_unavailable", %error, now);
                })
                .ok()
        } else {
            None
        };
        let mut response = json!(report);
        response["daily_relay_usage"] = json!(usage);
        Ok(response)
    }
}
