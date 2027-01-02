mod egress;
mod ledger;

use super::{MonthlyBudget, Settings};
use crate::storage::budget::{BudgetRecords, Window};
use anyhow::Result;
pub(super) use egress::{Egress, WriteAttempt};
pub use egress::{PairingOrigin, WriteOrigin};
use ledger::Ledger;

#[derive(Clone, Copy)]
pub(super) struct Limits {
    monthly: Option<MonthlyBudget>,
    public_daily: Option<u64>,
}

impl Limits {
    pub(super) const fn configured(settings: &Settings) -> Self {
        Self {
            monthly: settings.relay_budget,
            public_daily: settings.contribution.daily_bytes,
        }
    }

    const fn monthly_bytes(self) -> Option<u64> {
        match self.monthly {
            Some(budget) => Some(budget.bytes),
            None => None,
        }
    }
}

#[derive(Default)]
pub(super) struct Budgets {
    monthly: Ledger,
    public_daily: Ledger,
}

impl Budgets {
    pub(super) fn restore(records: BudgetRecords) -> Self {
        Self {
            monthly: Ledger::restore(records.monthly),
            public_daily: Ledger::restore(records.public_daily),
        }
    }

    pub(super) fn rollover(&self, limits: Limits, now: i64) -> Result<BudgetRecords> {
        Ok(BudgetRecords {
            monthly: match limits.monthly {
                Some(config) => self.monthly.rollover(
                    Window::BillingMonth {
                        reset_day: config.reset_day_utc,
                    },
                    now,
                )?,
                None => None,
            },
            public_daily: match limits.public_daily {
                Some(_) => self.public_daily.rollover(Window::PublicDay, now)?,
                None => None,
            },
        })
    }

    pub(super) fn advance(&mut self, records: BudgetRecords) {
        self.monthly.advance(records.monthly);
        self.public_daily.advance(records.public_daily);
    }

    pub(super) fn node_remaining(&self, settings: &Settings) -> u64 {
        self.monthly
            .remaining(Limits::configured(settings).monthly_bytes())
    }

    pub(super) fn public_remaining(&self, settings: &Settings) -> u64 {
        self.public_daily
            .remaining(settings.contribution.daily_bytes)
    }

    pub(super) fn public_exhausted(&self, settings: &Settings, timestamp: i64) -> bool {
        let daily = settings.contribution.daily_bytes;
        match daily {
            None => false,
            Some(0) => true,
            Some(_) => {
                self.public_daily.remaining(daily) == 0
                    && timestamp < self.public_daily.next_rollover(daily)
            }
        }
    }

    pub(super) fn next_rollover(&self, limits: Limits) -> i64 {
        self.monthly
            .next_rollover(limits.monthly_bytes())
            .min(self.public_daily.next_rollover(limits.public_daily))
    }

    fn ready(&self, limits: Limits) -> u64 {
        self.monthly
            .ready(limits.monthly_bytes())
            .min(self.public_daily.ready(limits.public_daily))
    }

    const fn charge(&mut self, limits: Limits, written: u64) {
        self.monthly.spend(limits.monthly_bytes(), written);
        self.public_daily.spend(limits.public_daily, written);
    }

    fn refill(&self, limits: Limits, requested: u64) -> BudgetRecords {
        let bytes = requested
            .min(self.monthly.remaining(limits.monthly_bytes()))
            .min(self.public_daily.remaining(limits.public_daily));
        BudgetRecords {
            monthly: self.monthly.refill(limits.monthly_bytes(), bytes),
            public_daily: self.public_daily.refill(limits.public_daily, bytes),
        }
    }

    const fn funded(&mut self, records: BudgetRecords) {
        self.monthly.funded(records.monthly);
        self.public_daily.funded(records.public_daily);
    }
}

#[cfg(test)]
#[path = "budget_tests.rs"]
mod tests;
