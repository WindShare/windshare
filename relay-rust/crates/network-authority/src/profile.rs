mod mailbox;

use crate::{
    Account, Authority, EmailDelivery, Environment, Fault, Nickname, Profile, RegistrationMode,
    Store,
    challenges::EmailOwner,
    registration::{RegistrationAttempt, digest},
    store::{key, load, save},
};
use anyhow::{Result, anyhow, ensure};
pub use mailbox::Mailbox;
pub(crate) use mailbox::parse_syntax;
use windshare_relay_access::{AccountId, entitlement::DAY_SECONDS};

const NICKNAME_INTERVAL: u64 = 30 * DAY_SECONDS;
const MAX_NICKNAME_CHARS: usize = 32;

pub enum EmailVerification {
    Registration { client_secret: String },
    Profile { bearer: String },
    PublicTest { session: String },
}

pub fn email_owner_key(canonical: &str) -> String {
    key("email", &digest(canonical))
}

impl<R: Store, E: Environment> Authority<R, E> {
    /// # Errors
    /// Requires a live credential and an eligible account nickname.
    pub fn set_nickname(&mut self, secret: &str, value: &str) -> Result<Profile> {
        let (credential, mut account) = self.authenticate(secret)?;
        let value = value.trim();
        ensure!(
            !value.is_empty()
                && value.chars().count() <= MAX_NICKNAME_CHARS
                && !value
                    .contains(|ch: char| ch.is_control() || matches!(ch, '\u{2028}' | '\u{2029}')),
            Fault::InvalidNickname
        );
        let now = self.environment.now();
        if let Some(current) = &account.profile.nickname {
            // A retry after a lost response must preserve the original deadline.
            if current.value == value {
                return Ok(account.profile);
            }
            if now < current.next_change_at {
                tracing::info!(event="nickname_change_deferred", account=?account.id, credential=?credential.id, next_change_at=current.next_change_at);
                return Err(Fault::NicknameCooldown {
                    profile: account.profile,
                }
                .into());
            }
        }
        account.profile.nickname = Some(Nickname {
            value: value.into(),
            next_change_at: now.saturating_add(NICKNAME_INTERVAL),
        });
        self.save_profile(account, "nickname", credential.id)
    }

    pub(crate) fn email_owner(&self, canonical: &str) -> Result<Option<AccountId>> {
        load(&self.store, &email_owner_key(canonical))
    }

    pub(crate) fn ensure_email_available(
        &self,
        canonical: &str,
        account: Option<AccountId>,
    ) -> Result<()> {
        let owner = self.email_owner(canonical)?;
        ensure!(
            owner.is_none() || owner == account,
            Fault::Denied {
                reason: "email_taken".into()
            }
        );
        Ok(())
    }

    /// # Errors
    /// Reports completed registrations before applying recipient and delivery rules.
    /// New deliveries require a supported mailbox, configured provider and available quota.
    pub fn prepare_email(
        &mut self,
        source: &str,
        verification: EmailVerification,
        address: &str,
        extra_domains: &[String],
    ) -> Result<(String, EmailDelivery)> {
        let recipient = || Mailbox::parse_with_extra_domains(address, extra_domains);
        let (owner, mailbox, active) = match verification {
            EmailVerification::Registration { client_secret } => {
                let attempt = RegistrationAttempt::from_secret(&client_secret)?;
                // The device may retry a failed local save after the provider
                // or the list of supported domains has changed.
                if attempt.is_issued(&self.store)? {
                    tracing::info!(event = "registration_email_already_issued", attempt = %attempt.fingerprint());
                    return Err(Fault::RegistrationIssued.into());
                }
                let mailbox = recipient()?;
                let mode = self.settings()?.registration.mode(self.account_count()?);
                ensure!(
                    mode == RegistrationMode::Email,
                    Fault::Denied {
                        reason: "email_registration_disabled".into()
                    }
                );
                let active = self
                    .registration_sender()?
                    .ok_or(Fault::RegistrationUnavailable)?;
                (
                    EmailOwner::Registration(self.registration_sends.begin(attempt)),
                    mailbox,
                    active,
                )
            }
            EmailVerification::Profile { bearer } => {
                let mailbox = recipient()?;
                let active = self.active_sender()?;
                let account = self.authenticate(&bearer)?.1.id;
                (EmailOwner::Account(account), mailbox, active)
            }
            EmailVerification::PublicTest { session } => {
                self.require_admin(&session)?;
                let active = self.active_sender()?;
                let mailbox = self.public_mail_probe(address, extra_domains)?;
                (EmailOwner::PublicTest(active.generation), mailbox, active)
            }
        };
        let delivery = self.issue_email_code(source, owner, &mailbox, active.generation)?;
        Ok((mailbox.into_address(), delivery))
    }

    /// # Errors
    /// The delivered code must match the current challenge for this account and address,
    /// and the canonical mailbox cannot already belong to another account.
    pub fn confirm_email(
        &mut self,
        secret: &str,
        address: Mailbox,
        challenge: &str,
        code: &str,
    ) -> Result<Profile> {
        let (credential, mut account) = self.authenticate(secret)?;
        if account.profile.email.as_deref() == Some(address.as_str()) {
            return Ok(account.profile);
        }
        // Verify ownership of the mailbox before checking uniqueness so unverified
        // callers cannot probe whether an address is bound to another account.
        self.verify_mailbox(
            &EmailOwner::Account(account.id),
            address.as_str(),
            challenge,
            code,
        )?;
        self.ensure_email_available(address.canonical(), Some(account.id))?;
        if let Some(previous) = account
            .profile
            .email
            .as_deref()
            .and_then(Mailbox::stored_identity)
            && previous != address.canonical()
        {
            let previous_key = email_owner_key(&previous);
            if load::<AccountId>(&self.store, &previous_key)? == Some(account.id) {
                self.store.delete(&previous_key)?;
            }
        }
        save(
            &mut self.store,
            &email_owner_key(address.canonical()),
            &account.id,
        )?;
        account.profile.email = Some(address.into_address());
        self.save_profile(account, "email", credential.id)
    }

    fn save_profile(
        &mut self,
        mut account: Account,
        field: &str,
        credential: [u8; 16],
    ) -> Result<Profile> {
        account.profile.revision = account
            .profile
            .revision
            .checked_add(1)
            .ok_or_else(|| anyhow!("profile revision exhausted"))?;
        save(&mut self.store, &key("account", &account.id), &account)?;
        tracing::info!(event="account_profile_updated", account=?account.id, ?credential, field, revision=account.profile.revision);
        Ok(account.profile)
    }
}
