use super::ThrottleTarget;
use crate::{
    Account, Authority, Credential, Environment, Fault, Rate, Store, registration::username_key,
    store::load,
};
use anyhow::Result;
use windshare_relay_access::AccountId;

const PASSWORD_CHANGE_SOURCE_RATE: Rate = Rate {
    burst: 5,
    refill_seconds: 60,
};
const PASSWORD_CHANGE_ACCOUNT_RATE: Rate = Rate {
    burst: 5,
    refill_seconds: 60,
};
const PASSWORD_CHANGE_GLOBAL_RATE: Rate = Rate {
    burst: 60,
    refill_seconds: 1,
};

// Picking a name often takes several tries. A shared network has more room
// than an individual account, and neither spends password rotation capacity.
const CONFLICTS_PER_SOURCE: Rate = Rate {
    burst: 30,
    refill_seconds: 5,
};
const CONFLICTS_PER_ACCOUNT: Rate = Rate {
    burst: 10,
    refill_seconds: 15,
};

impl<R: Store, E: Environment> Authority<R, E> {
    pub(crate) fn admit_password_change(
        &mut self,
        source: &str,
        secret: &str,
        name: &str,
    ) -> Result<(Credential, Account)> {
        let now = self.environment.now();
        let caller = self.checked_source(
            "account-password-source",
            source,
            PASSWORD_CHANGE_SOURCE_RATE,
            now,
        )?;
        let (credential, account) = match self.authenticate(secret) {
            Ok(authenticated) => authenticated,
            Err(error) => {
                // Failed credentials spend only the caller's source bucket without
                // touching account or global password-change capacity.
                if error.is::<Fault>() {
                    self.spend_budgets(now, [caller])?;
                }
                return Err(error);
            }
        };
        let changes = self.checked_budgets(
            now,
            [
                (
                    "account-password-account",
                    ThrottleTarget::Account(&account.id),
                    PASSWORD_CHANGE_ACCOUNT_RATE,
                ),
                (
                    "account-password-global",
                    ThrottleTarget::Global,
                    PASSWORD_CHANGE_GLOBAL_RATE,
                ),
            ],
        )?;
        // Never consult the index after either budget is exhausted. The two
        // outcomes commit disjoint charges in the host transaction.
        if account.username.as_deref() != Some(name) {
            self.ensure_username_available(source, name, account.id, now)?;
        }
        self.spend_budgets(now, changes.into_iter().chain([caller]))?;
        Ok((credential, account))
    }

    fn ensure_username_available(
        &mut self,
        source: &str,
        name: &str,
        account: AccountId,
        now: u64,
    ) -> Result<()> {
        // Decide before reading ownership so an exhausted caller sees the
        // same retry advice for taken and available names.
        let conflicts = self.checked_budgets(
            now,
            [
                (
                    "username-conflict-source",
                    ThrottleTarget::Source(source),
                    CONFLICTS_PER_SOURCE,
                ),
                (
                    "username-conflict-account",
                    ThrottleTarget::Account(&account),
                    CONFLICTS_PER_ACCOUNT,
                ),
            ],
        )?;
        let owner = load::<AccountId>(&self.store, &username_key(name))?;
        if owner.is_some_and(|id| id != account) {
            self.spend_budgets(now, conflicts)?;
            tracing::debug!(event = "username_conflict", account = ?account);
            return Err(Fault::Denied {
                reason: "username_taken".into(),
            }
            .into());
        }
        Ok(())
    }
}
