use super::Reporter;
use std::collections::{BTreeSet, HashSet};
use windshare_relay_access::{
    AccountId, Issuer,
    entitlement::ENTITLEMENT_LIFETIME,
    usage::{REPORT_INTERVAL_SECONDS, STATUS_BATCH_ENTRIES},
};

#[derive(Default)]
pub(super) struct Demand {
    pub forwarding: HashSet<AccountId>,
    pub pending: HashSet<AccountId>,
}

impl Reporter {
    pub(super) fn status_demand(&self, issuer: Issuer, now: u64) -> Demand {
        let flows = self.node.governor.forwarding_demand(issuer, now);
        // Only the lookup dispatcher may consume demand. A Status reply
        // can legitimately omit any of the accounts that it was sent.
        let mut pending = self.node.usage.lookups.outstanding();
        pending.extend(flows.unsettled);
        Demand {
            forwarding: flows.forwarding.into_iter().collect(),
            pending,
        }
    }
}

#[derive(Clone, Copy, Debug)]
pub(super) struct Rotation {
    forwarding: Cursor,
    pending: Cursor,
    idle: Cursor,
}

impl Rotation {
    pub(super) const fn new() -> Self {
        Self {
            forwarding: Cursor(None),
            pending: Cursor(None),
            idle: Cursor(None),
        }
    }

    pub(super) fn select(
        &mut self,
        residents: BTreeSet<AccountId>,
        demand: impl FnOnce() -> Demand,
    ) -> Vec<AccountId> {
        if residents.len() <= STATUS_BATCH_ENTRIES {
            *self = Self::new();
            return residents.into_iter().collect();
        }

        let demand = demand();
        let mut forwarding = Vec::new();
        let mut pending = Vec::new();
        let mut idle = Vec::new();
        for account in residents {
            if demand.forwarding.contains(&account) {
                forwarding.push(account);
            } else if demand.pending.contains(&account) {
                pending.push(account);
            } else {
                idle.push(account);
            }
        }

        let (pending_min, idle_min) = background_slots(forwarding.len(), pending.len(), idle.len());
        let mut batch = Vec::with_capacity(STATUS_BATCH_ENTRIES);
        self.forwarding.append(
            &forwarding,
            STATUS_BATCH_ENTRIES - pending_min - idle_min,
            &mut batch,
        );
        self.pending.append(
            &pending,
            STATUS_BATCH_ENTRIES - batch.len() - idle_min,
            &mut batch,
        );
        self.idle
            .append(&idle, STATUS_BATCH_ENTRIES - batch.len(), &mut batch);
        batch.sort_unstable();
        batch
    }
}

fn background_slots(forwarding: usize, pending: usize, idle: usize) -> (usize, usize) {
    // The heartbeat at valid_until is already too late. Protect enough
    // slots for live lanes to renew earlier, with progress for both other
    // groups even when the live population alone exceeds that capacity.
    const RENEWAL_BEATS: usize = ((ENTITLEMENT_LIFETIME - 1) / REPORT_INTERVAL_SECONDS) as usize;
    if pending + idle == 0 {
        return (0, 0);
    }
    let renewals = forwarding.div_ceil(RENEWAL_BEATS);
    let pending_floor = usize::from(pending != 0);
    let available = STATUS_BATCH_ENTRIES
        .saturating_sub(renewals)
        .max(pending_floor + usize::from(idle != 0));

    // Match a full sweep when it fits. If it cannot fit, spread the
    // remaining slots fairly across the two background groups. Rounding
    // both up independently must never displace the last live account.
    let turns = (forwarding + pending + idle)
        .div_ceil(STATUS_BATCH_ENTRIES)
        .max((pending + idle).div_ceil(available));
    let idle_min = idle.div_ceil(turns).min(available - pending_floor);
    let pending_min = pending.div_ceil(turns).min(available - idle_min);
    (pending_min, idle_min)
}

#[derive(Clone, Copy, Debug)]
struct Cursor(Option<AccountId>);

impl Cursor {
    fn append(&mut self, accounts: &[AccountId], slots: usize, batch: &mut Vec<AccountId>) {
        if accounts.len() <= slots {
            batch.extend_from_slice(accounts);
            self.0 = None;
            return;
        }
        // Resume by identity even if shares disappeared before the cursor.
        // Save the end of the circular walk before canonicalizing the wire list.
        let start = self
            .0
            .map_or(0, |last| accounts.partition_point(|id| *id <= last));
        batch.extend(
            accounts[start..]
                .iter()
                .chain(&accounts[..start])
                .take(slots),
        );
        self.0 = batch.last().copied();
    }
}
