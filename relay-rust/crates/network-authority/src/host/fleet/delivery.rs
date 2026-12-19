use super::{
    NetworkAuthority,
    reconcile::{self, DirectoryMirror, ReconcileMode, ReconcileOutcome},
};
use crate::{fleet::publication::KV_KEY, host::storage::Database};
use anyhow::Result;
use std::cell::Cell;
use worker::{Env, Storage};

// Cloudflare Workers KV enforces a 60 s minimum cache_ttl on reads.
const KV_AUDIT_CACHE_SECONDS: u64 = 60;
const MAX_JS_DATE_MS: u64 = 8_640_000_000_000_000;
// Clamp sub-second alarm re-arms so early alarm jitter past a cooldown boundary
// does not hot-spin while waiting for the remaining few milliseconds.
const MIN_ALARM_DELAY_MS: u64 = 500;

#[expect(
    clippy::cast_precision_loss,
    reason = "JavaScript Date's supported integer range is below 2^53"
)]
fn alarm_time(at_ms: u64) -> Result<worker::ScheduledTime> {
    anyhow::ensure!(
        at_ms <= MAX_JS_DATE_MS,
        "alarm timestamp exceeds JavaScript Date range"
    );
    Ok(worker::ScheduledTime::new(js_sys::Date::new(
        &wasm_bindgen::JsValue::from_f64(at_ms as f64),
    )))
}

struct KvMirror(worker::kv::KvStore);

impl DirectoryMirror for KvMirror {
    async fn read(&self) -> Result<Option<String>> {
        self.0
            .get(KV_KEY)
            .cache_ttl(KV_AUDIT_CACHE_SECONDS)
            .text()
            .await
            .map_err(|error| anyhow::anyhow!("{error}"))
    }

    async fn write(&self, body: &str) -> Result<()> {
        self.0
            .put(KV_KEY, body)
            .map_err(|error| anyhow::anyhow!("{error}"))?
            .execute()
            .await
            .map_err(|error| anyhow::anyhow!("{error}"))
    }
}

#[derive(Default)]
pub(in crate::host) struct DeliveryQueue {
    publishing: futures_util::lock::Mutex<()>,
    kv_alarm_deadline: Cell<Option<u64>>,
}

impl NetworkAuthority {
    pub(super) fn reconcile_and_schedule(
        &self,
        mode: ReconcileMode,
    ) -> impl Future<Output = Result<ReconcileOutcome>> + 'static {
        let queue = self.delivery.clone();
        let db = self.database();
        let storage = self.state.storage();
        let env = self.env.clone();
        async move { queue.run(mode, db, storage, env).await }
    }
}

impl DeliveryQueue {
    pub(super) fn alarm_fired(&self) {
        // A concurrent writer must consult alarm storage once this alarm has fired.
        self.kv_alarm_deadline.set(None);
    }

    async fn run(
        &self,
        mode: ReconcileMode,
        db: Result<Database>,
        storage: Storage,
        env: Env,
    ) -> Result<ReconcileOutcome> {
        let _writer = self.publishing.lock().await;
        let outcome = Self::reconcile_locked(mode, db, env)
            .await
            .inspect_err(|error| {
                tracing::warn!(event = "directory_kv_reconcile_failed", ?mode, %error);
            })?;
        self.sync_kv_alarm(outcome, storage)
            .await
            .inspect_err(|error| {
                tracing::warn!(event = "directory_kv_alarm_update_failed", ?outcome, %error);
            })?;
        Ok(outcome)
    }

    async fn reconcile_locked(
        mode: ReconcileMode,
        db: Result<Database>,
        env: Env,
    ) -> Result<ReconcileOutcome> {
        let mut db = db?;
        let mirror = KvMirror(
            env.kv("DIRECTORY")
                .map_err(|error| anyhow::anyhow!("{error}"))?,
        );
        reconcile::reconcile(&mut db, &mirror, mode, || worker::Date::now().as_millis()).await
    }

    async fn sync_kv_alarm(&self, outcome: ReconcileOutcome, storage: Storage) -> Result<()> {
        if let Some(delay_ms) = outcome.retry_after_ms() {
            let now_ms = worker::Date::now().as_millis();
            let deadline = now_ms.saturating_add(delay_ms.max(MIN_ALARM_DELAY_MS));
            if self
                .kv_alarm_deadline
                .get()
                .is_some_and(|at| at <= deadline)
            {
                return Ok(());
            }
            let existing = storage
                .get_alarm()
                .await
                .map_err(|error| anyhow::anyhow!("{error}"))?
                .and_then(|at| u64::try_from(at).ok());
            if let Some(at) = existing
                && at <= deadline
            {
                self.kv_alarm_deadline.set(Some(at));
                return Ok(());
            }
            storage
                .set_alarm(alarm_time(deadline)?)
                .await
                .map_err(|error| anyhow::anyhow!("{error}"))?;
            self.kv_alarm_deadline.set(Some(deadline));
            tracing::info!(
                event = "directory_kv_alarm_scheduled",
                ?outcome,
                delay_ms = deadline.saturating_sub(now_ms),
                deadline_ms = deadline
            );
            return Ok(());
        }
        if self.kv_alarm_deadline.get().is_some() {
            // KV is already synced (or rapid retries are intentionally exhausted);
            // clearing a redundant alarm is best-effort and must not fail the alarm handler.
            if let Err(error) = storage.delete_alarm().await {
                tracing::warn!(event = "directory_kv_alarm_clear_failed", ?outcome, %error);
            }
            // Invalidate the cached deadline either way so the next required arm
            // checks authoritative alarm storage instead of trusting a stale cache.
            self.kv_alarm_deadline.set(None);
        }
        Ok(())
    }
}
