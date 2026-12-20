use crate::{
    Account, Authority, Credential, Environment, Fault, PASSWORD_SALT_BYTES, PasswordVerifier,
    Registration, RegistrationOutcome, RegistrationPolicy, Session, Store, StoredPassword,
    admission::{LoginTarget, WorkIssuance},
    profile::{StoredProfile, email_owner_key},
    store::{key, load, save},
};
use anyhow::{Result, ensure};
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use sha2::{Digest, Sha256};
use windshare_relay_access::AccountId;

const MAX_USERNAME: usize = 64;
const CLIENT_SECRET_BYTES: usize = 32;
const ACCOUNT_COUNT_KEY: &str = "account-count";

pub mod delivery;

#[derive(Clone, Copy, PartialEq, Eq, PartialOrd, Ord)]
pub struct RegistrationAttempt([u8; 32]);

impl RegistrationAttempt {
    pub(crate) fn from_secret(secret: &str) -> Result<Self> {
        ensure!(
            URL_SAFE_NO_PAD
                .decode(secret)
                .is_ok_and(|bytes| bytes.len() == CLIENT_SECRET_BYTES),
            Fault::Invalid
        );
        Ok(Self(digest(secret)))
    }

    pub(crate) const fn digest(&self) -> &[u8; 32] {
        &self.0
    }

    pub(crate) fn is_issued(self, store: &impl Store) -> Result<bool> {
        Ok(load::<Credential>(store, &key("credential", self.digest()))?.is_some())
    }

    /// Domain-separated secondary digest for diagnostics so traces correlate
    /// retries without exposing the stored `credential/<digest>` lookup key.
    pub(crate) fn fingerprint(&self) -> String {
        let hash = Sha256::new()
            .chain_update(b"registration-attempt-log/")
            .chain_update(self.0)
            .finalize();
        URL_SAFE_NO_PAD.encode(&hash[..16])
    }
}

pub fn digest(secret: &str) -> [u8; 32] {
    Sha256::digest(secret.as_bytes()).into()
}

/// # Errors
/// Rejects empty, overly long or non-ASCII-identifier usernames.
pub fn username(name: &str) -> Result<String> {
    let name = name.trim().to_ascii_lowercase();
    ensure!(
        !name.is_empty()
            && name.len() <= MAX_USERNAME
            && name
                .bytes()
                .all(|byte| byte.is_ascii_alphanumeric() || b"._-".contains(&byte)),
        Fault::Invalid
    );
    Ok(name)
}

pub fn username_key(name: &str) -> String {
    format!("username/{name}")
}

impl<R: Store, E: Environment> Authority<R, E> {
    pub(crate) fn account_count(&self) -> Result<u64> {
        Ok(load(&self.store, ACCOUNT_COUNT_KEY)?.unwrap_or(0))
    }

    /// # Errors
    /// Refuses invalid or restricted registrations; retries preserve existing credentials.
    pub fn register_account(
        &mut self,
        source: &str,
        request: Registration,
        issuance: &mut WorkIssuance,
    ) -> Result<RegistrationOutcome> {
        let attempt = RegistrationAttempt::from_secret(request.client_secret())?;
        // Persisted client entropy makes a lost setup response safe to retry without
        // creating another principal or spending another registration slot.
        if attempt.is_issued(&self.store)? {
            return self
                .refresh(request.client_secret())
                .map(RegistrationOutcome::Existing);
        }
        let settings = self.settings()?;
        let account_count = self.account_count()?;
        let admission = self.admit_registration(
            source,
            attempt,
            &request,
            &settings,
            account_count,
            issuance,
        )?;
        let mode = admission.mode();
        let existing_owner = admission
            .verified_email()
            .map(|mailbox| self.email_owner(mailbox))
            .transpose()?
            .flatten();
        if let Some(existing_id) = existing_owner {
            // Email verification recovers the existing account with a new device
            // credential so reinstalls work while keeping one allowance and block
            // state per canonical mailbox.
            let source_bucket = admission.source_bucket().to_owned();
            admission.consume(&mut self.store)?;
            let account = self.ensure_account(existing_id)?;
            tracing::info!(
                event = "account_recovered_by_email",
                attempt = %attempt.fingerprint(),
                account = ?account.id,
                source_bucket = %source_bucket,
                ?mode,
            );
            return self
                .new_credential(account.id, request.into_client_secret())
                .map(RegistrationOutcome::Existing);
        }
        let source_bucket = admission.source_bucket().to_owned();
        let verified_email = admission.consume(&mut self.store)?;
        let id = self.environment.random()?;
        anyhow::ensure!(id != [0; 16], "account ID generator returned zero");
        let account = Account {
            id,
            created_at: self.environment.now(),
            username: None,
            password: None,
            profile: StoredProfile {
                revision: u64::from(verified_email.is_some()),
                email: verified_email,
                ..StoredProfile::default()
            },
        };
        if let Some(mailbox) = &account.profile.email {
            save(&mut self.store, &email_owner_key(mailbox), &id)?;
        }
        save(&mut self.store, &key("account", &id), &account)?;
        // Registration order is immutable, while accounts are updated only on login/profile edits.
        self.store.put(
            &crate::account_admin::index_key(account.created_at, &id),
            "",
        )?;
        let count = account_count + 1;
        save(&mut self.store, ACCOUNT_COUNT_KEY, &count)?;
        if RegistrationPolicy::is_milestone(count) {
            save(
                &mut self.store,
                &format!("review/{count}"),
                &self.environment.now(),
            )?;
            tracing::info!(event = "account_registration_milestone", count, policy = ?settings.registration,
                next_mode = ?settings.registration.mode(count));
        }
        tracing::info!(
            event = "account_created",
            attempt = %attempt.fingerprint(),
            account = ?id,
            source_bucket = %source_bucket,
            ?mode,
            count,
        );
        self.new_credential(id, request.into_client_secret())
            .map(RegistrationOutcome::Created)
    }

    fn load_account_login(&self, name: &str) -> Result<LoginTarget<(AccountId, StoredPassword)>> {
        let Some(id) = load::<AccountId>(&self.store, &username_key(name))? else {
            return Ok(LoginTarget::Unknown);
        };
        let account = load::<Account>(&self.store, &key("account", &id))?.ok_or(Fault::Invalid)?;
        Ok(account.password.map_or(LoginTarget::Unknown, |password| {
            LoginTarget::Found((id, password))
        }))
    }

    pub(crate) fn verify_account_login(
        &mut self,
        source: &str,
        name: &str,
        verifier: &PasswordVerifier,
    ) -> Result<Account> {
        let name = username(name)?;
        self.admit_account_login(
            source,
            |authority| authority.load_account_login(&name),
            verifier,
            Self::ensure_account,
        )
    }

    /// Authenticates an account password verifier and mints a fresh device credential.
    ///
    /// # Errors
    /// Refuses rate-limited sources, malformed usernames, wrong credentials, or blocked accounts.
    pub fn login(
        &mut self,
        source: &str,
        name: &str,
        verifier: &PasswordVerifier,
    ) -> Result<Session> {
        let account = self.verify_account_login(source, name, verifier)?;
        let secret = URL_SAFE_NO_PAD.encode(self.environment.random::<32>()?);
        self.new_credential(account.id, secret)
    }

    /// Sets or rotates the account username and password verifier atomically.
    ///
    /// # Errors
    /// Refuses rate-limited callers, revoked credentials, invalid inputs, or taken usernames.
    pub fn set_password(
        &mut self,
        source: &str,
        secret: &str,
        name: &str,
        verifier: &PasswordVerifier,
    ) -> Result<Session> {
        let name = username(name)?;
        let (credential, mut account) = self.admit_password_change(source, secret, &name)?;
        let salt = self.environment.random::<PASSWORD_SALT_BYTES>()?;
        let sealed = StoredPassword::seal(verifier, salt, self.environment.password_peppers());
        if account.username.as_deref() != Some(name.as_str()) {
            if let Some(previous) = &account.username {
                self.store.delete(&username_key(previous))?;
            }
            save(&mut self.store, &username_key(&name), &account.id)?;
        }
        let pepper_id = sealed.pepper_id().to_owned();
        account.username = Some(name);
        account.password = Some(sealed);
        save(&mut self.store, &key("account", &account.id), &account)?;
        tracing::info!(
            event = "account_login_changed",
            account = ?account.id,
            credential = ?credential.id,
            pepper_id,
        );
        self.refresh(secret)
    }

    fn new_credential(&mut self, account: AccountId, secret: String) -> Result<Session> {
        let credential = Credential {
            id: self.environment.random()?,
            account,
            secret_digest: digest(&secret),
            created_at: self.environment.now(),
            revoked: false,
        };
        save(
            &mut self.store,
            &key("credential", &credential.secret_digest),
            &credential,
        )?;
        save(
            &mut self.store,
            &key("credential-id", &credential.id),
            &credential.secret_digest,
        )?;
        let mut session = self.refresh(&secret)?;
        session.credential_secret = Some(secret);
        Ok(session)
    }
}
