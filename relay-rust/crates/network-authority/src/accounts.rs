use crate::{
    Account, Authority, Credential, Environment, Fault, PairingTicketResponse, Rate, Session,
    Store,
    admission::ThrottleTarget,
    registration::digest,
    store::{key, load, save},
};
use anyhow::{Result, anyhow, ensure};
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use windshare_relay_access::{
    AccountId, CredentialId,
    blocks::BlockEntry,
    entitlement::{DAY_SECONDS, Entitlement, expires_at as entitlement_expiry},
    ticket::{PairingTicket, Pickup, Ticket},
};

pub const ALLOWANCE_POLICY_VERSION_KEY: &str = "daily-bytes-version";
const INITIAL_ALLOWANCE_POLICY_VERSION: u64 = 1;

#[path = "accounts/daily_usage.rs"]
mod daily;
pub use daily::DailyUsageRecord;

/// Request-scoped allowance snapshot shared by every entitlement computed in one transaction.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct EntitlementPolicy {
    pub day: u64,
    pub valid_until: u64,
    pub daily_bytes: u64,
    pub daily_priority_seconds: u64,
    pub allowance_policy_version: u64,
}

impl EntitlementPolicy {
    pub fn evaluate(self, usage: &DailyUsageRecord) -> Result<Entitlement> {
        // Combine global allowance-limit revisions with per-account daily charge counts so
        // version increases strictly on state mutations without writing on read-only refreshes.
        let version = self
            .allowance_policy_version
            .checked_add(usage.version)
            .ok_or_else(|| anyhow!("entitlement version exhausted"))?;
        Ok(Entitlement {
            version,
            day: self.day,
            valid_until: self.valid_until,
            remaining_bytes: self.daily_bytes.saturating_sub(usage.bytes),
            remaining_priority_seconds: self
                .daily_priority_seconds
                .saturating_sub(usage.priority_seconds()),
        })
    }
}

impl<R: Store, E: Environment> Authority<R, E> {
    pub(crate) fn ensure_account(&self, id: AccountId) -> Result<Account> {
        if self.blocked(BlockEntry::Account(id))? {
            tracing::debug!(
                event = "account_auth_refused",
                account = ?id,
                reason = "account_blocked",
            );
            return Err(Fault::Denied {
                reason: "account_blocked".into(),
            }
            .into());
        }
        load(&self.store, &key("account", &id))?.ok_or_else(|| {
            tracing::debug!(
                event = "account_auth_refused",
                account = ?id,
                reason = "unknown_account",
            );
            Fault::Denied {
                reason: "unknown_account".into(),
            }
            .into()
        })
    }
    fn credential_for_secret(&self, secret: &str) -> Result<Credential> {
        ensure!(secret.len() <= 128, Fault::Invalid);
        let Some(credential) =
            load::<Credential>(&self.store, &key("credential", &digest(secret)))?
        else {
            tracing::debug!(event = "account_auth_refused", reason = "credentials");
            return Err(Fault::Denied {
                reason: "credentials".into(),
            }
            .into());
        };
        Ok(credential)
    }

    fn live_account(&self, credential: &Credential) -> Result<Account> {
        if credential.revoked {
            tracing::debug!(
                event = "account_auth_refused",
                account = ?credential.account,
                credential = ?credential.id,
                reason = "credential_revoked",
            );
            return Err(Fault::Denied {
                reason: "credential_revoked".into(),
            }
            .into());
        }
        self.ensure_account(credential.account)
    }

    pub(crate) fn authenticate(&self, secret: &str) -> Result<(Credential, Account)> {
        let credential = self.credential_for_secret(secret)?;
        let account = self.live_account(&credential)?;
        Ok((credential, account))
    }

    /// # Errors
    /// Requires a live account credential and an active signing generation.
    pub fn pairing_ticket(&self, secret: &str) -> Result<PairingTicketResponse> {
        // An exhausted or unavailable relay allowance cannot affect pickup admission.
        let (credential, _) = self.authenticate(secret)?;
        let ticket = PairingTicket::new(
            self.signing.generation,
            credential.account,
            credential.id,
            self.environment.now(),
            Pickup,
        );
        let signed = ticket
            .issue(self.signing.generation, &self.signing.key)
            .map_err(|error| anyhow!("pairing ticket signing: {error:?}"))?;
        tracing::info!(
            event = "account_pairing_ticket_issued",
            account = ?ticket.account,
            credential = ?ticket.credential,
            generation = ticket.key_id,
            expires_at = ticket.expires_at,
        );
        Ok(PairingTicketResponse {
            ticket: URL_SAFE_NO_PAD.encode(signed),
            certificate: self.signing.certificate.clone(),
        })
    }

    /// # Errors
    /// Revoked credentials and blocked accounts cannot obtain tickets; signing and storage failures propagate.
    pub fn refresh(&self, secret: &str) -> Result<Session> {
        let (credential, account) = self.authenticate(secret)?;
        let now = self.environment.now();
        let entitlement = self.entitlement_for(&account, now)?;
        let ticket = Ticket::new(
            self.signing.generation,
            credential.account,
            credential.id,
            now,
            entitlement,
        );
        let expires_at = ticket.expires_at;
        let signed = ticket
            .issue(self.signing.generation, &self.signing.key)
            .map_err(|error| anyhow!("ticket signing: {error:?}"))?;
        tracing::info!(
            event = "account_ticket_issued",
            account = ?credential.account,
            credential = ?credential.id,
            expires_at,
            version = entitlement.version,
            valid_until = entitlement.valid_until,
            remaining_priority_seconds = entitlement.remaining_priority_seconds,
        );
        Ok(Session {
            account: credential.account,
            credential: credential.id,
            credential_secret: None,
            username: account.username,
            profile: account.profile.into(),
            ticket: URL_SAFE_NO_PAD.encode(signed),
            expires_at,
            entitlement,
            certificate: self.signing.certificate.clone(),
        })
    }
    pub(crate) fn allowance_policy_version(&self) -> Result<u64> {
        Ok(load(&self.store, ALLOWANCE_POLICY_VERSION_KEY)?
            .unwrap_or(INITIAL_ALLOWANCE_POLICY_VERSION))
    }

    pub(crate) fn daily_usage(&self, id: &AccountId, day: u64) -> Result<DailyUsageRecord> {
        Ok(load(&self.store, &format!("{}/{day}", key("usage", id)))?.unwrap_or_default())
    }

    #[cfg(test)]
    pub(crate) fn daily_usage_bytes(&self, id: &AccountId, day: u64) -> Result<u64> {
        Ok(self.daily_usage(id, day)?.bytes)
    }

    pub(crate) fn entitlement_policy(&self, now: u64) -> Result<EntitlementPolicy> {
        let settings = self.settings()?;
        Ok(EntitlementPolicy {
            day: now / DAY_SECONDS,
            valid_until: entitlement_expiry(now),
            daily_bytes: settings.daily_bytes,
            daily_priority_seconds: settings.daily_priority_seconds,
            allowance_policy_version: self.allowance_policy_version()?,
        })
    }

    pub(crate) fn entitlement_for(&self, account: &Account, now: u64) -> Result<Entitlement> {
        let policy = self.entitlement_policy(now)?;
        let usage = self.daily_usage(&account.id, policy.day)?;
        policy.evaluate(&usage)
    }
    /// # Errors
    /// Only a live credential can revoke a device on its own account.
    pub fn revoke_credential(
        &mut self,
        source: &str,
        secret: &str,
        id: CredentialId,
    ) -> Result<()> {
        const SOURCE: &str = "revoke-source";
        const DEVICE_CLEANUP: Rate = Rate {
            burst: 10,
            refill_seconds: 60,
        };
        const GLOBAL: Rate = Rate {
            burst: 60,
            refill_seconds: 1,
        };
        let now = self.environment.now();
        let caller = self.checked_source(SOURCE, source, DEVICE_CLEANUP, now)?;
        let mut credential = match self.revocation_target(secret, id) {
            Ok(target) => target,
            Err(error) => {
                // Failed ownership proofs must never spend another account's budget.
                if error.is::<Fault>() {
                    self.spend_budgets(now, [caller])?;
                }
                return Err(error);
            }
        };
        if credential.revoked {
            return Ok(());
        }
        let budgets = self.checked_budgets(
            now,
            [
                (
                    "revoke-account",
                    ThrottleTarget::Account(&credential.account),
                    DEVICE_CLEANUP,
                ),
                ("revoke-global", ThrottleTarget::Global, GLOBAL),
            ],
        )?;
        self.spend_budgets(now, budgets.into_iter().chain([caller]))?;
        credential.revoked = true;
        save(
            &mut self.store,
            &key("credential", &credential.secret_digest),
            &credential,
        )?;
        let entry = self.append_revocation(id)?;
        tracing::warn!(event="credential_revoked",account=?credential.account,credential=?id,
            seq=entry.seq,expires_at=entry.expires_at);
        Ok(())
    }

    fn revocation_target(&self, secret: &str, id: CredentialId) -> Result<Credential> {
        let caller = self.credential_for_secret(secret)?;
        // A lost self-revocation reply must be retryable. This proves possession
        // only for the completed operation, never for access to another device.
        if caller.revoked && caller.id == id {
            return Ok(caller);
        }
        self.live_account(&caller)?;
        if caller.id == id {
            return Ok(caller);
        }
        let credential = self.credential_by_id(id)?.ok_or(Fault::Invalid)?;
        ensure!(
            credential.account == caller.account,
            Fault::Denied {
                reason: "credential_owner".into()
            }
        );
        Ok(credential)
    }

    pub(crate) fn credential_by_id(&self, id: CredentialId) -> Result<Option<Credential>> {
        let Some(digest) = load::<[u8; 32]>(&self.store, &key("credential-id", &id))? else {
            return Ok(None);
        };
        let credential: Credential = load(&self.store, &key("credential", &digest))?
            .ok_or_else(|| anyhow!("missing indexed credential"))?;
        ensure!(
            credential.id == id && credential.secret_digest == digest,
            "invalid credential index"
        );
        Ok(Some(credential))
    }
}
