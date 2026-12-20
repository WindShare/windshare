use super::{CheckedBudget, ThrottleTarget};
use crate::{
    Account, Authority, Environment, PasswordVerifier, Rate, Store, StoredPassword,
    password::invalid_credentials,
};
use anyhow::Result;
use windshare_relay_access::AccountId;

const LOGIN_FAILURE_SOURCE_RATE: Rate = Rate {
    burst: 10,
    refill_seconds: 60,
};
// Twice the single-source burst at the same refill rate so one attacking IP
// cannot drain an account below a full 10-attempt burst for another source
// within a source-bucket rotation window, while single-IP probing hits the
// source limit first for every username.
const ACCOUNT_FAILURE_RATE: Rate = Rate {
    burst: 20,
    refill_seconds: 60,
};
const ACCOUNT_FAILURE_GLOBAL_RATE: Rate = Rate {
    burst: 120,
    refill_seconds: 1,
};
const ADMIN_FAILURE_GLOBAL_RATE: Rate = Rate {
    burst: 30,
    refill_seconds: 2,
};

const SESSION_SOURCE_RATE: Rate = Rate {
    burst: 10,
    refill_seconds: 60,
};
const ACCOUNT_SESSION_RATE: Rate = Rate {
    burst: 10,
    refill_seconds: 60,
};
const ACCOUNT_SESSION_GLOBAL_RATE: Rate = Rate {
    burst: 120,
    refill_seconds: 1,
};
const ADMIN_SESSION_GLOBAL_RATE: Rate = Rate {
    burst: 30,
    refill_seconds: 2,
};

pub enum LoginTarget<T> {
    Unknown,
    Found(T),
}

impl<R: Store, E: Environment> Authority<R, E> {
    fn verify_failure_admission<const N: usize>(
        &mut self,
        now: u64,
        caller: CheckedBudget,
        limits: [(&str, ThrottleTarget<'_>, Rate); N],
        password: &StoredPassword,
        verifier: &PasswordVerifier,
        log_denied: impl FnOnce(),
    ) -> Result<()> {
        let failures = self.checked_budgets(now, limits)?;
        if password.verify(verifier, self.environment.password_peppers()) {
            return Ok(());
        }
        log_denied();
        self.spend_budgets(now, failures.into_iter().chain([caller]))?;
        Err(invalid_credentials().into())
    }

    pub(crate) fn admit_admin_login(
        &mut self,
        source: &str,
        lookup: impl FnOnce(&Self) -> Result<LoginTarget<StoredPassword>>,
        verifier: &PasswordVerifier,
    ) -> Result<()> {
        let now = self.environment.now();
        let caller = self.checked_source(
            "admin-failure-source",
            source,
            LOGIN_FAILURE_SOURCE_RATE,
            now,
        )?;
        let LoginTarget::Found(password) = lookup(self)? else {
            // Unknown administrator names spend only the caller's source bucket
            // so blind probing cannot exhaust the global administrator budget.
            tracing::debug!(event = "admin_login_denied", reason = "username");
            self.spend_budgets(now, [caller])?;
            return Err(invalid_credentials().into());
        };
        self.verify_failure_admission(
            now,
            caller,
            [(
                "admin-failure-global",
                ThrottleTarget::Global,
                ADMIN_FAILURE_GLOBAL_RATE,
            )],
            &password,
            verifier,
            || tracing::debug!(event = "admin_login_denied", reason = "password"),
        )?;
        self.throttle_all_at(
            now,
            [
                (
                    "admin-session-source",
                    ThrottleTarget::Source(source),
                    SESSION_SOURCE_RATE,
                ),
                (
                    "admin-session-global",
                    ThrottleTarget::Global,
                    ADMIN_SESSION_GLOBAL_RATE,
                ),
            ],
        )
    }

    pub(crate) fn admit_account_login(
        &mut self,
        source: &str,
        lookup: impl FnOnce(&Self) -> Result<LoginTarget<(AccountId, StoredPassword)>>,
        verifier: &PasswordVerifier,
        authorize: impl FnOnce(&Self, AccountId) -> Result<Account>,
    ) -> Result<Account> {
        let now = self.environment.now();
        let caller = self.checked_source(
            "account-failure-source",
            source,
            LOGIN_FAILURE_SOURCE_RATE,
            now,
        )?;
        let LoginTarget::Found((id, password)) = lookup(self)? else {
            // Never allocate a per-account or global bucket for an untrusted name.
            tracing::debug!(event = "account_login_denied", reason = "unknown_account");
            self.spend_budgets(now, [caller])?;
            return Err(invalid_credentials().into());
        };
        self.verify_failure_admission(
            now,
            caller,
            [
                (
                    "account-failure-account",
                    ThrottleTarget::Account(&id),
                    ACCOUNT_FAILURE_RATE,
                ),
                (
                    "account-failure-global",
                    ThrottleTarget::Global,
                    ACCOUNT_FAILURE_GLOBAL_RATE,
                ),
            ],
            &password,
            verifier,
            || tracing::debug!(event = "account_login_denied", account = ?id, reason = "password"),
        )?;
        // Only a verified caller may learn about account blocks. An account
        // denied by policy must not consume session issuance capacity.
        let account = authorize(self, id)?;
        self.throttle_all_at(
            now,
            [
                (
                    "account-session-source",
                    ThrottleTarget::Source(source),
                    SESSION_SOURCE_RATE,
                ),
                (
                    "account-session-account",
                    ThrottleTarget::Account(&id),
                    ACCOUNT_SESSION_RATE,
                ),
                (
                    "account-session-global",
                    ThrottleTarget::Global,
                    ACCOUNT_SESSION_GLOBAL_RATE,
                ),
            ],
        )?;
        Ok(account)
    }
}
