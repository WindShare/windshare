use super::{History, MAX_NODES, MINUTE, Minute, Outcome, heartbeat::Cursor};
use crate::{
    RelayReceipt, Store,
    store::{load, save},
};
use anyhow::Result;
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use serde::Deserialize;

const OPEN: &str = "monitor/open";
const LOAD_PREFIX: &str = "node-load/";
// At most twelve regular snapshots per busy minute. Sparse events save
// immediately. Only a second unsaved change inside the interval needs a timer.
const SNAPSHOT_INTERVAL: u64 = 5;

#[derive(Clone, Copy)]
pub(super) enum Change {
    Replayable,
    NeedsSnapshot,
}

#[derive(Default)]
pub(super) enum Schedule {
    #[default]
    Idle,
    Saved(u64),
    Due(u64),
}

impl Schedule {
    pub(super) fn expedite(&mut self) {
        *self = Self::Due(0);
    }

    pub(super) fn observe(&mut self, change: Change) {
        if matches!(change, Change::NeedsSnapshot) {
            match self {
                Self::Idle => self.expedite(),
                Self::Saved(at) => *self = Self::Due(*at + SNAPSHOT_INTERVAL),
                Self::Due(_) => {}
            }
        }
    }
}

pub struct Checkpoint {
    closed: Option<Cursor>,
    saved_at: u64,
}

#[derive(Deserialize)]
struct LoadRow {
    receipt: Option<RelayReceipt>,
}

impl History {
    // Restore before the first transaction can replace a node-load row. A
    // storage error must never turn an unread snapshot into an empty write.
    pub fn restore(store: &impl Store) -> Result<Self> {
        let mut history = Self::default();
        let mut minute = match load::<Minute>(store, OPEN) {
            Ok(Some(minute)) => minute,
            Ok(None) => return Ok(history),
            Err(error) if error.is::<serde_json::Error>() => {
                tracing::warn!(event = "monitor_checkpoint_invalid", %error);
                return Ok(history);
            }
            Err(error) => return Err(error),
        };
        let start = minute.first_at / MINUTE * MINUTE;
        let mut replayed = 0;
        for (id, raw) in store.scan(LOAD_PREFIX, Some(MAX_NODES))? {
            let row = match serde_json::from_str::<LoadRow>(&raw) {
                Ok(row) => row,
                Err(error) => {
                    tracing::warn!(event = "monitor_receipt_invalid", id, %error);
                    continue;
                }
            };
            let Some(receipt) = row.receipt else { continue };
            let (node, at) = receipt.identity();
            if at / MINUTE * MINUTE != start {
                continue;
            }
            let name = URL_SAFE_NO_PAD.encode(node);
            if id.strip_prefix(LOAD_PREFIX) != Some(&name)
                || minute.relays.get(&name).is_some_and(|beat| beat.last >= at)
            {
                continue;
            }
            minute.record(at, Outcome::RelayStatus(receipt));
            replayed += 1;
        }
        tracing::debug!(event = "monitor_checkpoint_resumed", start, replayed);
        history.pending.insert(start, minute);
        Ok(history)
    }

    pub fn save_delay(&self, now: u64) -> Option<u64> {
        let (&first, _) = self.pending.first_key_value()?;
        if first + MINUTE <= now {
            return Some(0);
        }
        match self.schedule {
            Schedule::Due(at) => Some(at.saturating_sub(now).min(SNAPSHOT_INTERVAL)),
            Schedule::Idle | Schedule::Saved(_) => None,
        }
    }

    // Closing, rolling up and retiring the snapshot must share a transaction.
    // A crash can then expose either the input or the result, never both.
    pub fn checkpoint(&self, store: &mut impl Store, now: u64) -> Result<Checkpoint> {
        let boundary = now / MINUTE * MINUTE;
        let closed = if let Some((&last, _)) = self.pending.range(..boundary).next_back() {
            self.persist(store, last)?
        } else {
            None
        };
        if let Some((_, minute)) = self.pending.range(boundary..).next() {
            save(store, OPEN, minute)?;
        } else if closed.is_some() {
            store.delete(OPEN)?;
        }
        Ok(Checkpoint {
            closed,
            saved_at: now,
        })
    }

    pub fn checkpoint_committed(&mut self, checkpoint: Checkpoint) -> usize {
        self.schedule = Schedule::Saved(checkpoint.saved_at);
        self.committed(checkpoint.closed)
    }
}
