use std::collections::{BTreeMap, BTreeSet};
use windshare_relay_access::{
    AccountId, Issuer,
    entitlement::{Allowance, DAY_SECONDS, Entitlement},
};

pub type AccountKey = (Issuer, AccountId);

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub struct QuotaBalance {
    pub remaining_bytes: u64,
    pub remaining_priority_seconds: u64,
}

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub struct Quota {
    pub day: u64,
    pub version: u64,
    pub valid_until: u64,
    pub balance: Option<QuotaBalance>,
}

impl Quota {
    pub(crate) const fn from_snapshot(snapshot: Entitlement, now: u64) -> Self {
        Self {
            day: snapshot.day,
            version: snapshot.version,
            valid_until: snapshot.valid_until,
            balance: Some(QuotaBalance {
                remaining_bytes: snapshot.remaining_bytes,
                remaining_priority_seconds: snapshot.remaining_priority_seconds,
            }),
        }
        .at(now)
    }

    const fn order_key(self) -> (u64, u64, u64) {
        (self.day, self.version, self.valid_until)
    }

    const fn at(mut self, now: u64) -> Self {
        // Keep `valid_until` as part of the monotonic watermark after expiry so
        // replaying an old snapshot cannot revive allowance even under clock rollback.
        if now >= self.valid_until {
            self.balance = None;
        }
        self
    }

    fn deadline(self) -> u128 {
        // Active grants retire when `valid_until` passes; expired watermarks stay
        // until the end of the UTC day so older tickets cannot roll them back.
        if self.balance.is_some() {
            u128::from(self.valid_until)
        } else {
            (u128::from(self.day) + 1) * u128::from(DAY_SECONDS)
        }
    }

    pub(super) fn allowance(self, now: u64) -> Allowance {
        self.balance.map_or(Allowance::Stale, |balance| {
            Entitlement {
                day: self.day,
                version: self.version,
                valid_until: self.valid_until,
                remaining_bytes: balance.remaining_bytes,
                remaining_priority_seconds: balance.remaining_priority_seconds,
            }
            .allowance(now)
        })
    }
}

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
struct Entry {
    quota: Quota,
    // Highest outbox checkpoint epoch reflected by an authority snapshot for this account.
    settled_epoch: u64,
}

#[derive(Default)]
pub(super) struct Quotas {
    accounts: BTreeMap<AccountKey, Entry>,
    deadlines: BTreeSet<(u128, AccountKey)>,
    day_floor: u64,
}

impl Quotas {
    pub(super) fn snapshot(&self, key: AccountKey) -> Option<Quota> {
        self.scheduling_state(key).0
    }

    pub(super) fn scheduling_state(&self, key: AccountKey) -> (Option<Quota>, u64) {
        self.accounts
            .get(&key)
            .copied()
            .filter(|entry| entry.quota.day >= self.day_floor)
            .map_or((None, 0), |entry| (Some(entry.quota), entry.settled_epoch))
    }

    pub(super) fn allowance(&self, key: AccountKey, now: u64) -> Allowance {
        self.snapshot(key)
            .map_or(Allowance::Stale, |quota| quota.allowance(now))
    }

    pub(super) fn advance(&mut self, key: AccountKey, next: Quota, now: u64) -> bool {
        let day_floor = self.day_floor.max(now / DAY_SECONDS);
        if next.day < day_floor {
            return false;
        }
        let previous = self.accounts.get(&key).copied();
        let settled_epoch = if let Some(previous) = previous {
            if previous.quota.day >= day_floor && next.order_key() <= previous.quota.order_key() {
                return false;
            }
            self.deadlines.remove(&(previous.quota.deadline(), key));
            if previous.quota.day == next.day {
                previous.settled_epoch
            } else {
                0
            }
        } else {
            0
        };
        self.insert(
            key,
            Entry {
                quota: next.at(now),
                settled_epoch,
            },
        );
        true
    }

    pub(super) fn mark_settled(&mut self, key: AccountKey, day: u64, epoch: u64) -> bool {
        if epoch == 0 {
            return false;
        }
        let Some(entry) = self.accounts.get_mut(&key) else {
            return false;
        };
        if entry.quota.day != day || epoch <= entry.settled_epoch {
            return false;
        }
        entry.settled_epoch = epoch;
        true
    }

    pub(super) fn needs_retire(&self, day: u64, now: u64) -> bool {
        let day_floor = self.day_floor.max(day).max(now / DAY_SECONDS);
        let effective_now = now.max(day_floor.saturating_mul(DAY_SECONDS));
        day_floor > self.day_floor
            || self
                .deadlines
                .first()
                .is_some_and(|&(deadline, _)| deadline <= u128::from(effective_now))
    }

    pub(super) fn retire_before(&mut self, day: u64, now: u64) -> usize {
        self.day_floor = self.day_floor.max(day).max(now / DAY_SECONDS);
        let now = now.max(self.day_floor.saturating_mul(DAY_SECONDS));
        let mut retired = 0;
        while let Some((deadline, key)) = self.deadlines.first().copied() {
            if deadline > u128::from(now) {
                break;
            }
            self.deadlines.pop_first();
            let entry = self.accounts.remove(&key).expect("indexed quota");
            if entry.quota.day >= self.day_floor {
                self.insert(
                    key,
                    Entry {
                        quota: entry.quota.at(now),
                        settled_epoch: entry.settled_epoch,
                    },
                );
            }
            retired += 1;
        }
        retired
    }

    fn insert(&mut self, key: AccountKey, entry: Entry) {
        self.accounts.insert(key, entry);
        self.deadlines.insert((entry.quota.deadline(), key));
    }
}

#[cfg(test)]
#[path = "quota_tests.rs"]
mod tests;
