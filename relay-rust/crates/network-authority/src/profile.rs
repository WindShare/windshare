mod mailbox;

use crate::{
    Account, Authority, EmailDelivery, Environment, Fault, Nickname, Profile, RegistrationMode,
    Store,
    challenges::{DeliveryTarget, EmailOwner},
    registration::{RegistrationAttempt, digest},
    store::{key, load, save},
};
use anyhow::{Result, anyhow, ensure};
pub use mailbox::Mailbox;
#[cfg(target_arch = "wasm32")]
pub use mailbox::parse_syntax;
use serde::{Deserialize, Serialize};
use windshare_relay_access::{AccountId, entitlement::DAY_SECONDS};

const NICKNAME_INTERVAL: u64 = 30 * DAY_SECONDS;
const MAX_NICKNAME_CHARS: usize = 32;

pub enum EmailVerification {
    Registration { client_secret: String },
    Profile { bearer: String },
    PublicTest { session: String },
}

// The ownership index is internal. Clients and the console only see the verified address.
#[derive(Clone, Debug, Default, Serialize, Deserialize)]
pub struct StoredProfile {
    pub revision: u64,
    pub nickname: Option<Nickname>,
    pub email: Option<Mailbox>,
}

impl From<StoredProfile> for Profile {
    fn from(stored: StoredProfile) -> Self {
        Self {
            revision: stored.revision,
            nickname: stored.nickname,
            email: stored.email.map(Mailbox::into_address),
        }
    }
}

pub fn email_owner_key(mailbox: &Mailbox) -> String {
    key("email", &digest(mailbox.canonical()))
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
                return Ok(account.profile.into());
            }
            if now < current.next_change_at {
                tracing::info!(event="nickname_change_deferred", account=?account.id, credential=?credential.id, next_change_at=current.next_change_at);
                return Err(Fault::NicknameCooldown {
                    profile: account.profile.into(),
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

    pub(crate) fn email_owner(&self, mailbox: &Mailbox) -> Result<Option<AccountId>> {
        load(&self.store, &email_owner_key(mailbox))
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
        let direct = || {
            Mailbox::parse_with_extra_domains(address, extra_domains).map(DeliveryTarget::Direct)
        };
        let (owner, target, active) = match verification {
            EmailVerification::Registration { client_secret } => {
                let attempt = RegistrationAttempt::from_secret(&client_secret)?;
                // The device may retry a failed local save after the provider
                // or the list of supported domains has changed.
                if attempt.is_issued(&self.store)? {
                    tracing::info!(event = "registration_email_already_issued", attempt = %attempt.fingerprint());
                    return Err(Fault::RegistrationIssued.into());
                }
                let target = direct()?;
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
                    target,
                    active,
                )
            }
            EmailVerification::Profile { bearer } => {
                let target = direct()?;
                let active = self.active_sender()?;
                let account = self.authenticate(&bearer)?.1.id;
                (EmailOwner::Account(account), target, active)
            }
            EmailVerification::PublicTest { session } => {
                self.require_admin(&session)?;
                let active = self.active_sender()?;
                let target = self.public_mail_probe(address, extra_domains)?;
                (EmailOwner::PublicTest(active.generation), target, active)
            }
        };
        self.issue_email_code(source, owner, target, active.generation)
    }

    /// # Errors
    /// A change requires a supported recipient, a current proof for this account
    /// and address, and a mailbox that does not belong to another account.
    pub fn confirm_email(
        &mut self,
        secret: &str,
        address: &str,
        challenge: &str,
        code: &str,
        extra_domains: &[String],
    ) -> Result<Profile> {
        let (credential, mut account) = self.authenticate(secret)?;
        let recipient = mailbox::Recipient::parse(address)?;
        let address = recipient.address();
        // A retry after a lost response only reads the committed profile. An alias
        // with the same owner still changes the delivery address and needs a proof.
        if account
            .profile
            .email
            .as_ref()
            .is_some_and(|bound| bound.as_str() == address)
        {
            tracing::debug!(event = "profile_email_already_bound", account = ?account.id,
                credential = ?credential.id, revision = account.profile.revision);
            return Ok(account.profile.into());
        }
        // Do not release the old recovery address for an unsupported replacement.
        // Leave the code usable if support returns before it expires.
        recipient
            .require_supported(extra_domains)
            .inspect_err(|_| {
                tracing::debug!(event = "profile_email_domain_unsupported", account = ?account.id,
                credential = ?credential.id, revision = account.profile.revision);
            })?;
        // Verify ownership of the mailbox before checking uniqueness so unverified
        // callers cannot probe whether an address is bound to another account.
        let verified =
            self.verify_mailbox(&EmailOwner::Account(account.id), &address, challenge, code)?;
        let owner_key = email_owner_key(&verified);
        ensure!(
            load::<AccountId>(&self.store, &owner_key)?.is_none_or(|owner| owner == account.id),
            Fault::Denied {
                reason: "email_taken".into()
            }
        );
        if let Some(previous) = &account.profile.email
            && previous.canonical() != verified.canonical()
        {
            let previous_key = email_owner_key(previous);
            if load::<AccountId>(&self.store, &previous_key)? == Some(account.id) {
                self.store.delete(&previous_key)?;
            }
        }
        save(&mut self.store, &owner_key, &account.id)?;
        account.profile.email = Some(verified);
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
        Ok(account.profile.into())
    }
}
