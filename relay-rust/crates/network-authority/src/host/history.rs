use super::{
    Instance, MILLIS_PER_SECOND, NetworkAuthority, now_seconds, routes,
    storage::{self, Database},
};
use crate::{
    Fault,
    monitoring::{Outcome, Range},
};
use anyhow::{Context, Result};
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
    pub(super) fn record_history(&self, outcome: Option<Outcome>) {
        // Some handler failures precede the first business transaction.
        if outcome.is_some() && !self.schema_ready.get() && self.database().is_err() {
            return;
        }
        let Some(history) = self.instance.history.get() else {
            return;
        };
        let now = now_seconds();
        if let Some(outcome) = outcome {
            history
                .borrow_mut()
                .record(&Database::new(&self.state), now, outcome);
        }
        let Some(delay) = history.borrow().save_delay(now) else {
            return;
        };
        if self.instance.saving_history.replace(true) {
            return;
        }
        let state = Rc::clone(&self.state);
        let instance = Rc::clone(&self.instance);
        // A single bounded trailing write coalesces bursts. New arrivals join
        // it without extending the deadline or touching the directory alarm.
        self.state.wait_until(async move {
            if delay > 0 {
                let millis = u32::try_from(delay * MILLIS_PER_SECOND).unwrap_or_default();
                if js_sys::futures::JsFuture::from(wait_ms(millis))
                    .await
                    .is_err()
                {
                    tracing::warn!(event = "monitor_timer_failed", now, delay);
                }
            }
            instance.flush(&state).await;
            instance.saving_history.set(false);
        });
    }
}

impl Instance {
    async fn flush(self: &Rc<Self>, state: &worker::State) {
        let Some(history) = self.history.get() else {
            return;
        };
        for attempt in 1..=MAX_ATTEMPTS {
            let now = now_seconds();
            let pending = Rc::clone(self);
            let mut database = Database::new(state);
            let result = storage::transaction(state, move || {
                pending
                    .history
                    .get()
                    .context("monitor unavailable")?
                    .borrow()
                    .checkpoint(&mut database, now)
            });
            match result {
                Ok(next) => {
                    let count = history.borrow_mut().checkpoint_committed(next);
                    tracing::debug!(event = "monitor_checkpoint_committed", now, attempt, count);
                    return;
                }
                Err(error) => {
                    tracing::warn!(event = "monitor_checkpoint_failed", now, attempt, %error);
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
        tracing::warn!(event = "monitor_flush_deferred", now = now_seconds());
    }

    pub(super) fn history_report(&self, store: &Database, query: &Query) -> Result<Value> {
        let range = match query.range.as_deref() {
            Some("hours") => Range::Hours,
            Some("days") => Range::Days,
            _ => return Err(Fault::Invalid.into()),
        };
        let now = now_seconds();
        let history = self.history.get().context("monitor unavailable")?.borrow();
        let node = match (query.node.as_deref(), query.start.as_deref()) {
            (None, Some(start)) => {
                let start = start.parse().map_err(|_| Fault::Invalid)?;
                let nodes = history.compare(store, now, range, start)?;
                return Ok(json!({ "nodes": nodes }));
            }
            (Some(key), None) => Some(routes::node_key(key)?),
            (None, None) => None,
            (Some(_), Some(_)) => return Err(Fault::Invalid.into()),
        };
        let report = history.report(store, now, range, node.as_ref())?;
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
