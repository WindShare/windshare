use super::{MINUTE, Member, Minute, activity, rollup::RelayMinute};
use crate::{
    Store,
    nodes::{REPORT_STALE_SECONDS, last_reported_at},
    store::load,
};
use serde::{Deserialize, Serialize};
use std::{collections::BTreeMap, ops::Range};

#[derive(Serialize, Deserialize)]
struct Baseline {
    enabled_version: u64,
    anchor: Anchor,
}

// A relay that has never reported can legitimately have no node-load row.
// Losing a previously observed heartbeat breaks the evidence for its clock.
#[derive(Clone, Copy, Serialize, Deserialize)]
enum Anchor {
    // A watch gives a lower bound on silence. It cannot prove that the
    // relay was fresh when observation began.
    Watching(u64),
    Reported(u64),
    #[serde(skip)]
    // No evidence for the interval before this receipt. Only the new
    // starting point, if known, carries over into the next checkpoint.
    Gap(Option<u64>),
}

impl Anchor {
    fn reconcile(self, latest: Option<u64>, start: u64, first_at: u64) -> Self {
        let since = match self {
            Self::Reported(at) if latest.is_none_or(|t| t < at) => return Self::Gap(None),
            Self::Reported(at) | Self::Watching(at) => at,
            Self::Gap(_) => return self,
        };
        match latest {
            Some(at) if at > first_at => Self::Gap(None),
            // A receipt lost earlier in this minute cannot certify its prefix
            // when the checkpoint only establishes a watch.
            Some(at) if at > start && matches!(self, Self::Watching(_)) => Self::Gap(Some(at)),
            // The row proves only the last receipt. Earlier lost receipts
            // may have shortened an apparent outage before that point.
            Some(at) if at > since.saturating_add(REPORT_STALE_SECONDS) => Self::Gap(Some(at)),
            Some(at) if at > since => Self::Reported(at),
            _ => self,
        }
    }

    fn advance(self, first_at: u64, receipt: Option<&RelayMinute>) -> Self {
        if let Some(beat) = receipt {
            return Self::Reported(beat.last);
        }
        match self {
            Self::Gap(Some(at)) => Self::Reported(at),
            Self::Gap(None) => Self::Watching(first_at),
            _ => self,
        }
    }
}

impl RelayMinute {
    // Without a continuous clock the predecessor can rule out a timeout,
    // but it cannot prove the relay was enabled throughout an apparent gap.
    fn covers_start(&self, start: u64) -> bool {
        self.first == start
            || self.previous_reported_at.is_some_and(|at| {
                at <= start && at.saturating_add(REPORT_STALE_SECONDS) >= self.first
            })
    }
}

#[derive(Default, Serialize, Deserialize)]
pub struct Cursor {
    pub(super) end: u64,
    latest: BTreeMap<String, Baseline>,
}

impl Cursor {
    pub(super) fn resume(
        store: &impl Store,
        pending: &BTreeMap<u64, Minute>,
        until: u64,
    ) -> Option<Self> {
        #[derive(Deserialize)]
        struct Checkpoint {
            cursor: Cursor,
        }
        let (&start, first) = pending.first_key_value()?;
        if start + MINUTE > until {
            return None;
        }
        let slot_start = start.checked_sub(MINUTE)?;
        let mut cursor = match load::<Checkpoint>(store, &activity::key(slot_start)) {
            Ok(Some(slot)) if slot.cursor.end == start => slot.cursor,
            Err(error) => {
                tracing::warn!(event="monitor_heartbeat_checkpoint_unavailable",start,%error);
                return None;
            }
            _ => return None,
        };
        // The adjacent slot covers only completed minutes. A status committed
        // earlier in this open minute may have outlived the previous collector.
        for (id, baseline) in &mut cursor.latest {
            let Some(member) = first
                .members
                .get(id)
                .filter(|m| m.enabled_version == baseline.enabled_version)
            else {
                continue;
            };
            // A deferred flush can run after a later minute overwrote node-load.
            let receipt = pending.values().find_map(|m| m.relays.get(&member.key));
            let latest = receipt.map_or_else(
                || last_reported_at(store, &member.key),
                |beat| Ok(beat.previous_reported_at),
            );
            baseline.anchor = match latest {
                Ok(at) => baseline.anchor.reconcile(at, start, first.first_at),
                Err(error) => {
                    tracing::warn!(event="monitor_heartbeat_unavailable",start,id,%error);
                    Anchor::Gap(None)
                }
            };
            if let Anchor::Gap(reported_at) = baseline.anchor {
                tracing::debug!(event = "monitor_heartbeat_gap", start, id, reported_at);
            }
        }
        tracing::debug!(
            event = "monitor_heartbeat_resumed",
            start,
            nodes = cursor.latest.len()
        );
        Some(cursor)
    }

    pub(super) fn closing(start: u64) -> Self {
        Self {
            end: start + MINUTE,
            ..Self::default()
        }
    }

    pub(super) fn observe(
        &mut self,
        previous: &Self,
        id: &str,
        member: &Member,
        first_at: u64,
        receipt: Option<&RelayMinute>,
    ) -> Option<Range<u64>> {
        let enabled_version = member.enabled_version;
        let prior = previous.latest.get(id);
        let anchor = prior
            .filter(|b| b.enabled_version == enabled_version)
            .map_or(Anchor::Watching(first_at), |b| b.anchor);
        self.latest.insert(
            id.to_owned(),
            Baseline {
                enabled_version,
                anchor: anchor.advance(first_at, receipt),
            },
        );
        let until = receipt.map_or(self.end, |beat| beat.first);
        let since = match anchor {
            Anchor::Gap(_) => return None,
            Anchor::Reported(at) => at,
            // Even an uncertain start proves silence once the entire grace
            // period has elapsed under continuous observation.
            Anchor::Watching(at) if at.saturating_add(REPORT_STALE_SECONDS) < until => at,
            Anchor::Watching(_) => {
                let beat = receipt?;
                // A first report or a known reactivation starts its own lifetime.
                let initial = prior.map_or_else(
                    || beat.previous_reported_at.is_none(),
                    |b| b.enabled_version != enabled_version,
                );
                let start = self.end - MINUTE;
                if initial || beat.covers_start(start) {
                    return Some(until..until);
                }
                tracing::debug!(
                    event = "monitor_heartbeat_prefix_unverified",
                    start,
                    id,
                    previous_reported_at = beat.previous_reported_at,
                    until
                );
                return None;
            }
        };
        let from = previous.end.max(since.saturating_add(REPORT_STALE_SECONDS));
        Some(from.min(until)..until)
    }
}
