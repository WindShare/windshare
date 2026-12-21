use super::{AccessObject, Database, failure, key, random, trace};
use crate::attempt_limit::RateLimitOutcome;
use serde_json::json;
use windshare_relay_access::{
    Credential, Digest, Enrollment, EnrollmentState, InventoryCredential,
};
use windshare_relay_console::{
    access::{AccessError, AccessStore, DevicePrincipal},
    credentials::{CredentialUsage, RevokedCredentialPosition},
    http::ConsoleError,
    text_id,
};
use worker::Result;

const ENROLLMENT_ATTEMPTS: u32 = 30;
const GLOBAL_ENROLLMENT_ATTEMPTS: u32 = 1000;

pub(super) struct CloudflareAccessStore<'a> {
    db: &'a Database,
    enrollment_source_scope: Option<String>,
}

impl<'a> CloudflareAccessStore<'a> {
    pub(super) const fn new(db: &'a Database, enrollment_source_scope: Option<String>) -> Self {
        Self {
            db,
            enrollment_source_scope,
        }
    }

    pub(super) fn owner_principal(db: &Database) -> Result<[u8; 16]> {
        if let Some(principal) = db.get("principal:owner")? {
            return Ok(principal);
        }
        let principal: [u8; 16] = random()?;
        db.put("principal:owner", &principal, None)?;
        Ok(principal)
    }
}

impl AccessStore for CloudflareAccessStore<'_> {
    type Error = worker::Error;

    fn fill_random(&mut self, dest: &mut [u8]) -> Result<()> {
        getrandom::fill(dest).map_err(|error| failure(format!("Worker entropy: {error}")))
    }

    fn check_enrollment_rate_limit(
        &mut self,
        now: u64,
    ) -> std::result::Result<(), AccessError<worker::Error>> {
        let source_scope = self
            .enrollment_source_scope
            .as_deref()
            .ok_or_else(|| AccessError::Store(failure("missing enrollment source bucket")))?;
        if let RateLimitOutcome::Limited { retry_after_ms } = AccessObject::consume_rate_limits(
            self.db,
            &[
                ("enroll:global", GLOBAL_ENROLLMENT_ATTEMPTS),
                (source_scope, ENROLLMENT_ATTEMPTS),
            ],
            now,
        )
        .map_err(AccessError::Store)?
        {
            trace(
                "access_rate_limited",
                &json!({"operation": "enroll", "retry_after_ms": retry_after_ms}),
            );
            return Err(ConsoleError::too_many_requests("slow_down", retry_after_ms).into());
        }
        Ok(())
    }

    fn pending_enrollment_count(&self) -> Result<usize> {
        self.db.pending_enrollments()
    }

    fn enrollment_by_claimant(&self, claimant: Digest) -> Result<Option<Enrollment>> {
        let Some(id) = self.db.get::<[u8; 16]>(&key("request", &claimant.0))? else {
            return Ok(None);
        };
        self.db.get(&key("enrollment", &id))
    }

    fn enrollment(&self, id: &[u8; 16]) -> Result<Option<Enrollment>> {
        self.db.get(&key("enrollment", id))
    }

    fn list_pending_enrollments(&self) -> Result<Vec<Enrollment>> {
        self.db.list_pending_enrollments()
    }

    fn save_enrollment(&mut self, enrollment: &Enrollment) -> Result<()> {
        // Installed receipts stay durable while their credential exists so a failed
        // final client disk write can safely retry even after the approval window.
        let expires = (!matches!(enrollment.state, EnrollmentState::Installed { .. }))
            .then_some(enrollment.expires_at);
        self.db
            .put(&key("enrollment", &enrollment.id), enrollment, expires)?;
        self.db.put(
            &key("request", &enrollment.claim_digest.0),
            &enrollment.id,
            expires,
        )
    }

    fn credential_usage(&self) -> Result<CredentialUsage> {
        Ok(CredentialUsage {
            owner_issued: self.db.active_credentials()?,
            account_bound: 0,
        })
    }

    fn credential(&self, id: &[u8; 16]) -> Result<Option<Credential>> {
        self.db.get(&key("credential", id))
    }

    fn list_active_credentials(&self) -> Result<Vec<InventoryCredential>> {
        Ok(self
            .db
            .list_active_credentials()?
            .into_iter()
            .map(InventoryCredential::owner_issued)
            .collect())
    }

    fn list_revoked_credentials(
        &self,
        after: Option<&RevokedCredentialPosition>,
        limit: usize,
    ) -> Result<Vec<InventoryCredential>> {
        Ok(self
            .db
            .revoked_credentials(after, limit)?
            .into_iter()
            .map(InventoryCredential::owner_issued)
            .collect())
    }

    fn device_principal(&mut self, _credential_id: &[u8; 16]) -> Result<DevicePrincipal> {
        Self::owner_principal(self.db).map(DevicePrincipal::Owner)
    }

    fn save_credential(&mut self, credential: &Credential) -> Result<bool> {
        self.db.save_credential(credential)?;
        Ok(true)
    }

    fn cancel_installed_credential(&mut self, id: &[u8; 16], _now: u64) -> Result<()> {
        self.db.remove_credential(*id)?;
        self.db.queue_termination(&text_id(id))
    }
}
