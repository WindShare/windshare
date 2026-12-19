use crate::{
    Authority, Environment, Fault, Mailbox, Store,
    challenges::EmailOwner,
    profile::parse_syntax,
    registration::digest,
    store::{key, load, save},
};
use anyhow::{Result, ensure};
use serde::{Deserialize, Serialize};

#[derive(Debug, Serialize, PartialEq, Eq)]
#[serde(tag = "state", rename_all = "snake_case")]
pub enum MailReadiness {
    Disabled,
    Unverified { sender: String },
    Verified { sender: String, verified_at: u64 },
}

impl MailReadiness {
    pub(crate) const fn verified(&self) -> bool {
        matches!(self, Self::Verified { .. })
    }
}

#[derive(Debug, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum MailFailureReason {
    Timeout,
    Sender,
    Plan,
    Limit,
    Recipient,
    Rejected,
}

#[derive(Debug, Serialize, Deserialize)]
pub struct MailFailure {
    pub at: u64,
    pub reason: MailFailureReason,
}

fn check_key(sender: &str) -> String {
    key("public-mail-check", &digest(sender))
}

fn failure_key(sender: &str) -> String {
    key("last-mail-failure", &digest(sender))
}

// Only the operator's sender determines the keys. Never persist recipient
// details or let a single failed delivery invalidate the sender's inbox check.
pub fn save_check(store: &mut impl Store, sender: &str, at: u64) -> Result<()> {
    save(store, &check_key(sender), &at)
}

#[cfg(target_arch = "wasm32")]
pub fn save_failure(store: &mut impl Store, sender: &str, failure: &MailFailure) -> Result<()> {
    save(store, &failure_key(sender), failure)
}

impl<R: Store, E: Environment> Authority<R, E> {
    pub(crate) fn mail_readiness(&self) -> Result<MailReadiness> {
        let Some(sender) = self.environment.mail_sender() else {
            return Ok(MailReadiness::Disabled);
        };
        Ok(load(&self.store, &check_key(sender))?.map_or_else(
            || MailReadiness::Unverified {
                sender: sender.into(),
            },
            |verified_at| MailReadiness::Verified {
                sender: sender.into(),
                verified_at,
            },
        ))
    }

    pub(super) fn last_mail_failure(&self) -> Result<Option<MailFailure>> {
        let Some(sender) = self.environment.mail_sender() else {
            return Ok(None);
        };
        load(&self.store, &failure_key(sender))
    }

    pub(crate) fn public_mail_probe(
        &mut self,
        address: &str,
        extra_domains: &[String],
    ) -> Result<(EmailOwner, Mailbox)> {
        let sender = self
            .environment
            .mail_sender()
            .ok_or(Fault::EmailDeliveryUnavailable)?;
        let owner = EmailOwner::PublicTest(digest(sender));
        let (local, domain) = parse_syntax(address)?;
        ensure!(!local.contains('+'), Fault::InvalidEmail);
        // A verified destination can receive mail even on a restricted plan.
        // A fresh subaddress reaches the same inbox without reusing that exemption.
        let tag = u64::from_be_bytes(self.environment.random()?);
        let target = format!("{local}+ws{tag:016x}@{domain}");
        let mailbox = Mailbox::parse_with_extra_domains(&target, extra_domains)?;
        Ok((owner, mailbox))
    }

    /// # Errors
    /// Requires an administrator and an unexpired test code for this sender and recipient.
    pub fn confirm_public_mail(
        &mut self,
        session: &str,
        address: &str,
        challenge: &str,
        code: &str,
    ) -> Result<super::PolicySnapshot> {
        self.require_admin(session)?;
        let sender = self
            .environment
            .mail_sender()
            .ok_or(Fault::EmailDeliveryUnavailable)?
            .to_owned();
        let fingerprint = digest(&sender);
        self.verify_mailbox(
            &EmailOwner::PublicTest(fingerprint),
            address,
            challenge,
            code,
        )?;
        save_check(&mut self.store, &sender, self.environment.now())?;
        tracing::info!(
            event = "public_mail_verified",
            sender_fingerprint = %crate::store::key("sender", &fingerprint),
        );
        self.policy_snapshot(self.settings()?)
    }
}
