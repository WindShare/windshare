use super::{Budget, ThrottleTarget};
use crate::{
    Account, Authority, Environment, Fault, PasswordVerifier, Rate, Store, StoredPassword,
    password::invalid_credentials,
    registration::username,
    store::{key, load},
};
use anyhow::Result;
use windshare_relay_access::AccountId;

const SOURCE_RATE: Rate = Rate {
    burst: 10,
    refill_seconds: 60,
};
const ACCOUNT_RATE: Rate = Rate {
    burst: 10,
    refill_seconds: 60,
};
const NETWORK_RATE: Rate = Rate {
    burst: 120,
    refill_seconds: 1,
};
const ADMIN_RATE: Rate = Rate {
    burst: 30,
    refill_seconds: 2,
};

// Leave room for a typo and a correction from another source. The reserve is
// part of each shared limit, so distributed failures still have a hard ceiling.
const TYPO_ALLOWANCE: u64 = 1;
const RESERVE_DIVISOR: u64 = 3;

impl Budget<'_> {
    fn failure_wait(&self, source: &Self, now: u64) -> u64 {
        let priority_wait =
            source
                .bucket
                .wait_for(&source.rate, source.rate.burst - TYPO_ALLOWANCE, now);
        let reserved = self.rate.burst / RESERVE_DIVISOR;
        let ordinary_wait = self.bucket.wait_for(&self.rate, reserved + 1, now);
        // Whichever happens first: ordinary capacity refills, or this caller
        // qualifies for the reserve and at least one shared credit is available.
        ordinary_wait.min(priority_wait.max(self.retry_after(now)))
    }
}

impl<R: Store, E: Environment> Authority<R, E> {
    fn verify_login<const N: usize>(
        &mut self,
        now: u64,
        source: Budget<'static>,
        limits: [(&'static str, ThrottleTarget<'_>, Rate); N],
        verify: impl FnOnce(&Self) -> Result<bool>,
    ) -> Result<()> {
        let failures =
            self.checked_budgets(now, limits, |budget| budget.failure_wait(&source, now))?;
        if verify(self)? {
            return Ok(());
        }
        tracing::debug!(
            event = "login_denied",
            scope = source.scope,
            reason = "credentials"
        );
        self.spend_budgets(now, failures.into_iter().chain([source]))?;
        Err(invalid_credentials().into())
    }

    pub(crate) fn admit_admin_login(
        &mut self,
        source: &str,
        verify: impl FnOnce(&Self) -> Result<bool>,
    ) -> Result<()> {
        let now = self.environment.now();
        let caller = self.checked_source("admin-failure-source", source, SOURCE_RATE, now)?;
        // There is one administrator. Every valid name follows the same checks
        // and spends the same failure capacity, including under backpressure.
        self.verify_login(
            now,
            caller,
            [("admin-failure-global", ThrottleTarget::Global, ADMIN_RATE)],
            verify,
        )?;
        self.throttle_all([
            (
                "admin-session-source",
                ThrottleTarget::Source(source),
                SOURCE_RATE,
            ),
            ("admin-session-global", ThrottleTarget::Global, ADMIN_RATE),
        ])
    }

    fn account_password(&self, name: &str) -> Result<Option<(AccountId, StoredPassword)>> {
        let Some(id) = load::<AccountId>(&self.store, &format!("username/{name}"))? else {
            return Ok(None);
        };
        let account = load::<Account>(&self.store, &key("account", &id))?.ok_or(Fault::Invalid)?;
        Ok(account.password.map(|password| (id, password)))
    }

    pub(crate) fn verify_account_login(
        &mut self,
        source: &str,
        name: &str,
        verifier: &PasswordVerifier,
    ) -> Result<Account> {
        let now = self.environment.now();
        let caller = self.checked_source("account-failure-source", source, SOURCE_RATE, now)?;
        let name = username(name)?;
        let Some((id, password)) = self.account_password(&name)? else {
            // Never allocate a shared bucket for an untrusted name.
            self.spend_budgets(now, [caller])?;
            return Err(invalid_credentials().into());
        };
        self.verify_login(
            now,
            caller,
            [
                (
                    "account-failure-account",
                    ThrottleTarget::Account(&id),
                    ACCOUNT_RATE,
                ),
                (
                    "account-failure-global",
                    ThrottleTarget::Global,
                    NETWORK_RATE,
                ),
            ],
            |authority| Ok(password.verify(verifier, authority.environment.password_peppers())),
        )?;

        // Only a verified caller may learn about account blocks. An account
        // denied by policy must not consume session issuance capacity.
        let account = self.ensure_account(id)?;
        self.throttle_all([
            (
                "account-session-source",
                ThrottleTarget::Source(source),
                SOURCE_RATE,
            ),
            (
                "account-session-account",
                ThrottleTarget::Account(&id),
                ACCOUNT_RATE,
            ),
            (
                "account-session-global",
                ThrottleTarget::Global,
                NETWORK_RATE,
            ),
        ])?;
        Ok(account)
    }
}
