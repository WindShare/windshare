use crate::{
    Authority, Environment, Fault, Mailbox, Store,
    challenges::{DeliveryTarget, EmailOwner},
    registration::digest,
    store::{key, load, save},
};
use anyhow::{Result, anyhow, ensure};
use serde::{Deserialize, Serialize};

const ACTIVE_SENDER: &str = "public-mail-sender";
const CHECK_PREFIX: &str = "public-mail-check";
const FAILURE_PREFIX: &str = "last-mail-failure";

#[derive(Clone, Copy, Debug, Serialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum MailDisabled {
    MissingSender,
    InvalidSender,
    InvalidBinding,
}

#[derive(Debug, Serialize, PartialEq, Eq)]
#[serde(tag = "state", rename_all = "snake_case")]
pub enum MailReadiness {
    Disabled {
        reason: MailDisabled,
    },
    Configured {
        sender: String,
        verified_at: Option<u64>,
        delivery: PublicDelivery,
    },
}

impl MailReadiness {
    pub(crate) const fn permits_registration(&self) -> bool {
        matches!(self, Self::Configured { delivery, .. } if delivery.permits_registration())
    }
}

#[derive(Clone, Copy, Debug, Serialize, Deserialize, PartialEq, Eq)]
#[serde(tag = "state", rename_all = "snake_case")]
pub enum PublicDelivery {
    NeedsTest,
    Ready,
    Blocked { at: u64, reason: ConfigurationFault },
}

impl PublicDelivery {
    const fn permits_registration(self) -> bool {
        matches!(self, Self::Ready)
    }
}

#[derive(Clone, Copy, Debug, Serialize, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum ConfigurationFault {
    Sender,
    DomainUnavailable,
    DomainNotConfigured,
    Plan,
    AccountSuspended,
}

#[derive(Clone, Copy, Debug, Serialize, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum MailFailureReason {
    Timeout,
    NotReady,
    RateLimit,
    DailyLimit,
    DeliveryNotAllowed,
    AddressSuppressed,
    ServiceUnavailable,
    Rejected,
    #[serde(untagged)]
    Configuration(ConfigurationFault),
}

#[derive(Clone, Copy, Debug, Serialize, Deserialize, PartialEq, Eq)]
pub struct MailFailure {
    pub at: u64,
    pub reason: MailFailureReason,
}

// A sender can be selected again. Its previous check is useful to the operator,
// but only a test from the active generation can authorize public delivery.
#[derive(Serialize, Deserialize)]
pub struct ActiveSender {
    fingerprint: [u8; 32],
    pub(crate) generation: u64,
    delivery: PublicDelivery,
}

impl ActiveSender {
    pub(crate) fn observe(store: &mut impl Store, sender: &str) -> Result<Self> {
        let fingerprint = digest(sender);
        let mut active = load::<Self>(store, ACTIVE_SENDER)?.unwrap_or(Self {
            fingerprint,
            generation: 0,
            delivery: PublicDelivery::NeedsTest,
        });
        if active.generation == 0 || active.fingerprint != fingerprint {
            active.fingerprint = fingerprint;
            active.transition(store, PublicDelivery::NeedsTest)?;
        }
        Ok(active)
    }

    fn transition(&mut self, store: &mut impl Store, delivery: PublicDelivery) -> Result<()> {
        // The test belongs to the operator. Registration and profile codes belong
        // to their recipients and must survive a change of sender or entitlement.
        if self.generation != 0 && delivery != PublicDelivery::Ready {
            store.delete(&EmailOwner::PublicTest(self.generation).key())?;
        }
        self.generation = self
            .generation
            .checked_add(1)
            .ok_or_else(|| anyhow!("mail generation exhausted"))?;
        self.delivery = delivery;
        save(store, ACTIVE_SENDER, self)?;
        tracing::info!(event = "public_mail_changed",
            sender_fingerprint = %key("sender", &self.fingerprint),
            generation = self.generation, ?delivery);
        Ok(())
    }

    pub(crate) const fn permits_registration(&self) -> bool {
        self.delivery.permits_registration()
    }

    fn verified(&mut self, store: &mut impl Store, at: u64) -> Result<()> {
        save(store, &key(CHECK_PREFIX, &self.fingerprint), &at)?;
        self.transition(store, PublicDelivery::Ready)
    }
}

#[cfg(test)]
pub fn save_check(store: &mut impl Store, sender: &str, at: u64) -> Result<()> {
    ActiveSender::observe(store, sender)?.verified(store, at)
}

pub fn is_current(store: &impl Store, generation: u64) -> Result<bool> {
    Ok(load::<ActiveSender>(store, ACTIVE_SENDER)?.is_some_and(|s| s.generation == generation))
}

#[cfg(any(test, target_arch = "wasm32"))]
pub fn save_failure(
    store: &mut impl Store,
    sender: &str,
    generation: u64,
    failure: MailFailure,
) -> Result<Option<ConfigurationFault>> {
    let fingerprint = digest(sender);
    let mut applied_block = None;
    if let MailFailureReason::Configuration(reason) = failure.reason {
        // Sends are asynchronous. An old refusal cannot undo a newer inbox check.
        if let Some(mut active) = load::<ActiveSender>(store, ACTIVE_SENDER)?
            && active.fingerprint == fingerprint
            && active.generation == generation
        {
            active.transition(
                store,
                PublicDelivery::Blocked {
                    at: failure.at,
                    reason,
                },
            )?;
            applied_block = Some(reason);
        } else {
            tracing::debug!(event = "stale_mail_refusal", generation, ?reason);
        }
    }
    // A later delivery failure may change diagnostics, never the active block.
    save(store, &key(FAILURE_PREFIX, &fingerprint), &failure)?;
    Ok(applied_block)
}

impl<R: Store, E: Environment> Authority<R, E> {
    pub(crate) fn active_sender(&mut self) -> Result<ActiveSender> {
        let sender = self
            .environment
            .mail_sender()
            .map_err(|_| Fault::EmailDeliveryUnavailable)?;
        ActiveSender::observe(&mut self.store, sender)
    }

    // Admission and a later send must agree even when the sender changed between them.
    pub(crate) fn registration_sender(&mut self) -> Result<Option<ActiveSender>> {
        let Ok(sender) = self.environment.mail_sender() else {
            return Ok(None);
        };
        let active = ActiveSender::observe(&mut self.store, sender)?;
        Ok(active.permits_registration().then_some(active))
    }

    pub(super) fn mail_snapshot(&mut self) -> Result<(MailReadiness, Option<MailFailure>)> {
        let sender = match self.environment.mail_sender() {
            Ok(sender) => sender,
            Err(reason) => return Ok((MailReadiness::Disabled { reason }, None)),
        };
        let active = ActiveSender::observe(&mut self.store, sender)?;
        let mail = MailReadiness::Configured {
            sender: sender.into(),
            verified_at: load(&self.store, &key(CHECK_PREFIX, &active.fingerprint))?,
            delivery: active.delivery,
        };
        // Diagnostics must never prevent a policy edit or a recovery test.
        let failure = self
            .store
            .get(&key(FAILURE_PREFIX, &active.fingerprint))?
            .and_then(|row| {
                serde_json::from_str(&row)
                    .map_err(|_| {
                        tracing::warn!(
                            event = "mail_diagnostic_unreadable",
                            generation = active.generation
                        );
                    })
                    .ok()
            });
        Ok((mail, failure))
    }

    pub(crate) fn public_mail_probe(
        &mut self,
        address: &str,
        extra_domains: &[String],
    ) -> Result<DeliveryTarget> {
        ensure!(!address.contains('+'), Fault::InvalidEmail);
        let inbox = Mailbox::parse_with_extra_domains(address, extra_domains)?;
        // A verified destination can receive mail even on a restricted plan.
        // The fresh alias must avoid that exemption without resetting the inbox quota.
        let tag = u64::from_be_bytes(self.environment.random()?);
        let alias = inbox.as_str().replacen('@', &format!("+ws{tag:016x}@"), 1);
        let destination = Mailbox::parse_with_extra_domains(&alias, extra_domains)?;
        Ok(DeliveryTarget::PublicProbe { inbox, destination })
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
        let mut active = self.active_sender()?;
        self.verify_mailbox(
            &EmailOwner::PublicTest(active.generation),
            address,
            challenge,
            code,
        )?;
        active.verified(&mut self.store, self.environment.now())?;
        self.policy_snapshot(self.settings()?)
    }
}
