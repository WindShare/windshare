use super::{Console, Reply, Result, database};
use crate::node::access::PublicAccess;
use rusqlite::params;
use serde_json::{Value, json};
use windshare_relay_access::{
    Enrollment, Issuer, Refusal,
    device_login::{Approval, Invitation},
    trust::Generation,
};
use windshare_relay_console::http::{ConsoleError, required_str};

impl Console {
    fn login_url(&self, issuer: Issuer) -> Option<&str> {
        let service = self.0.account_service.as_ref()?;
        (service.issuer().ok()? == issuer).then_some(&service.url)
    }
    fn login_generation(&self, now: u64) -> Option<Generation> {
        let issuer = self.0.account_service.as_ref()?.issuer().ok()?;
        self.0
            .access
            .public_access(now)?
            .login
            .filter(|generation| generation.issuer == issuer)
    }
    pub(crate) fn login_page(&self, access: &PublicAccess) -> Option<String> {
        self.login_url(access.login?.issuer)
            .map(|url| format!("{}/device", url.trim_end_matches('/')))
    }
    pub(super) fn account_invitation(
        &self,
        enrollment: &Enrollment,
        now_ms: u64,
    ) -> Result<Option<String>> {
        let Some(generation) = self.login_generation(now_ms / 1000) else {
            return Ok(None);
        };
        let invite = Invitation {
            node: self.0.node_key.verifying_key().to_bytes(),
            issuer: generation.issuer,
            enrollment: enrollment.id,
            origin: self.origin().to_owned(),
            device: enrollment.device_name.clone(),
            code: enrollment.user_code.clone(),
            expires_ms: enrollment.expires_at,
        };
        Ok(Some(invite.issue(&self.0.node_key).map_err(|e| {
            anyhow::anyhow!("device invitation: {e:?}")
        })?))
    }
    pub(super) fn approve_account(
        &self,
        tx: &database::Management<'_>,
        body: &Value,
    ) -> Result<Reply> {
        let db = &tx.db;
        let now = tx.now();
        let denied = || ConsoleError::from_refusal(Refusal::AccessDenied);
        let generation = self.login_generation(now / 1000).ok_or_else(denied)?;
        let grant = Approval::verify(
            required_str(body, "approval")?,
            generation,
            self.0.node_key.verifying_key().to_bytes(),
            now,
        )
        .map_err(|_| denied())?;
        let mut e = database::enrollment(db, &grant.enrollment)?
            .ok_or_else(|| ConsoleError::from_refusal(Refusal::Expired))?;
        let binding = crate::node::access::BoundAccount {
            issuer: grant.issuer,
            account: grant.account,
        };
        if let Some(credential) = e
            .approved_credential(now)
            .map_err(ConsoleError::from_refusal)?
        {
            if credential != e.id || database::binding(db, &credential)? != Some(binding) {
                return Err(denied().into());
            }
        } else {
            let usage = database::credential_usage(db)?;
            if let Err(limit) = usage.require_account_slot() {
                // Keep the code usable for owner approval. No account is bound on refusal.
                e.defer_approval(limit);
                database::save_enrollment(db, &e)?;
                tracing::debug!(
                    event = "account_credential_capacity_reached",
                    enrollment = ?e.id,
                    ?limit,
                    account_bound = usage.account_bound,
                    owner_issued = usage.owner_issued
                );
                return Err(ConsoleError::from(limit).into());
            }
            e.approve_pending(e.id, now)
                .map_err(ConsoleError::from_refusal)?;
            db.execute(
                "INSERT INTO console_account_bindings(credential,issuer,account) VALUES(?1,?2,?3)",
                params![
                    e.id.as_slice(),
                    grant.issuer.as_slice(),
                    grant.account.as_slice()
                ],
            )?;
            database::save_enrollment(db, &e)?;
            tracing::info!(event="service_device_bound",enrollment=?e.id,account=?grant.account);
        }
        self.0
            .access
            .refresh(grant.issuer, grant.account, grant.entitlement, now / 1000);
        Ok(Reply::ok(json!({"ok":true})))
    }
}
