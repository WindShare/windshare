use super::{AlarmState, Loaded, ShareRelayObject, failure, io, storage::Database};
use anyhow::Result as HostResult;
use serde_json::json;

impl ShareRelayObject {
    fn reclaimable(&self) -> HostResult<bool> {
        let loaded = self.loaded.borrow();
        match &*loaded {
            Loaded::Ready(ready) => {
                if !ready.runtime.can_collect() || !self.registrations.idle(ready) {
                    return Ok(false);
                }
                if !ready.database.can_collect()? {
                    return Ok(false);
                }
            }
            Loaded::Cold => {
                // A hibernated control-only object can wake without a durable image.
                if Database::open(&self.state)?.has_schema() {
                    return Ok(false);
                }
            }
        }
        Ok(!self.state.get_websockets().iter().any(io::is_open))
    }

    pub(super) async fn collect_idle(&self) -> worker::Result<bool> {
        // Recheck after the retirement round trip. No await may separate that
        // check from acquiring the storage input gate. deleteAll also cancels
        // alarms on our Workers compatibility date.
        if !self.reclaimable().map_err(failure)? {
            return Ok(false);
        }
        *self.loaded.borrow_mut() = Loaded::Cold;
        self.alarm.set(AlarmState::Unknown);
        let storage = self.state.storage();
        self.state
            .block_concurrency_while(async move { storage.delete_all().await })
            .await?;
        worker::console_log!(
            "{}",
            json!({
                "platform": "cloudflare", "event": "share_storage_collected",
                "object": self.state.id().to_string(),
            })
        );
        Ok(true)
    }
}
