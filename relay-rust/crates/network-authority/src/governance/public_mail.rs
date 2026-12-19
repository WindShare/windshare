use crate::{
    Authority, Environment, Fault, MailCapability, Mailbox, Store,
    challenges::EmailOwner,
    profile::parse_syntax,
    registration::digest,
    store::{load, save},
};
use anyhow::{Result, ensure};

const VERIFIED_SENDER: &str = "public-mail-sender";

impl<R: Store, E: Environment> Authority<R, E> {
    pub(crate) fn mail_capability(&self) -> Result<MailCapability> {
        let Some(sender) = self.environment.mail_sender() else {
            return Ok(MailCapability::Disabled);
        };
        Ok(
            if load::<String>(&self.store, VERIFIED_SENDER)?.as_deref() == Some(sender) {
                MailCapability::Public
            } else {
                MailCapability::ProfileOnly
            },
        )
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
    ) -> Result<()> {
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
        save(&mut self.store, VERIFIED_SENDER, &sender)?;
        tracing::info!(
            event = "public_mail_verified",
            sender_fingerprint = %crate::store::key("sender", &fingerprint),
        );
        Ok(())
    }
}
