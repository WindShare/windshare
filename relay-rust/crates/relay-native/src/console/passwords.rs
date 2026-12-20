//! Only password operations serialize with each other. A session can still be
//! logged out or expire while the password calculation has no database guard.
#[cfg(test)]
#[path = "passwords_tests.rs"]
mod tests;

use super::{Console, Digest, Reply, Result, database, random, sessions};
use argon2::{
    Argon2,
    password_hash::{PasswordHash, PasswordHasher, PasswordVerifier, SaltString},
};
use rusqlite::{Connection, OptionalExtension, params};
use serde_json::Value;
use windshare_relay_console::http::{ConsoleError, required_str};

const MIN_PASSWORD: usize = 12;
const MAX_PASSWORD: usize = 256;
const MAX_LOGIN_ATTEMPTS: u32 = 12;

#[derive(Clone, Copy, Debug)]
pub(super) enum PasswordAction {
    Initialize,
    Login,
    Change,
}

enum PasswordCheck {
    Initialize,
    Login(String),
    Change(String),
}

enum Verified {
    Initialize { hash: String },
    Login { expected: String },
    Change { expected: String, hash: String },
}

const fn invalid() -> ConsoleError {
    ConsoleError::bad_request("invalid_request")
}

fn stored_password(db: &Connection) -> Result<Option<String>> {
    Ok(db
        .query_row("SELECT password FROM console_owner WHERE id=1", [], |r| {
            r.get(0)
        })
        .optional()?)
}

fn require_session(db: &Connection, session: &str, now: u64) -> Result<()> {
    if !sessions::authenticated(db, session, now)? {
        return Err(ConsoleError::unauthorized("login_required").into());
    }
    Ok(())
}

fn hash_password(password: &str) -> Result<String> {
    if !(MIN_PASSWORD..=MAX_PASSWORD).contains(&password.len()) {
        return Err(invalid().into());
    }
    let salt = SaltString::encode_b64(&random::<16>()?).map_err(|_| invalid())?;
    Ok(Argon2::default()
        .hash_password(password.as_bytes(), &salt)
        .map_err(|_| invalid())?
        .to_string())
}

fn matches_password(stored: &str, password: &str) -> bool {
    password.len() <= MAX_PASSWORD
        && PasswordHash::new(stored).is_ok_and(|hash| {
            Argon2::default()
                .verify_password(password.as_bytes(), &hash)
                .is_ok()
        })
}

impl PasswordCheck {
    fn verify(self, body: &Value) -> Result<Verified> {
        match self {
            Self::Initialize => Ok(Verified::Initialize {
                hash: hash_password(required_str(body, "password")?)?,
            }),
            Self::Login(expected) => {
                if !matches_password(&expected, required_str(body, "password")?) {
                    return Err(ConsoleError::unauthorized("invalid_password").into());
                }
                Ok(Verified::Login { expected })
            }
            Self::Change(expected) => {
                let current = required_str(body, "current_password")?;
                let next = required_str(body, "new_password")?;
                if !(MIN_PASSWORD..=MAX_PASSWORD).contains(&next.len()) {
                    return Err(invalid().into());
                }
                if !matches_password(&expected, current) {
                    return Err(ConsoleError::forbidden("invalid_password").into());
                }
                Ok(Verified::Change {
                    expected,
                    hash: hash_password(next)?,
                })
            }
        }
    }
}

impl Console {
    pub(super) fn password_request(
        &self,
        action: PasswordAction,
        body: &Value,
        session: &str,
        now: impl Fn() -> Result<u64>,
    ) -> Result<Reply> {
        let result = self
            .begin_password(action, body, session, &now)
            .and_then(|check| check.verify(body))
            .and_then(|verified| self.finish_password(verified, session, now));
        let reply = match result {
            Ok(reply) => reply,
            Err(error) => Reply::from_console_error(error.downcast::<ConsoleError>()?),
        };
        tracing::debug!(
            event = "node_console_password",
            ?action,
            status = reply.status.as_u16()
        );
        Ok(reply)
    }

    fn begin_password(
        &self,
        action: PasswordAction,
        body: &Value,
        session: &str,
        now: impl FnOnce() -> Result<u64>,
    ) -> Result<PasswordCheck> {
        let mut db = self.lock_db()?;
        let tx = db.transaction()?;
        let now = now()?;
        database::cleanup(&tx, now)?;
        let check = match action {
            PasswordAction::Initialize => {
                if sessions::initialized(&tx)?
                    || Digest::of(required_str(body, "token")?.as_bytes()) != self.0.bootstrap
                {
                    return Err(ConsoleError::forbidden("initialization_consumed").into());
                }
                PasswordCheck::Initialize
            }
            PasswordAction::Login => {
                let stored =
                    stored_password(&tx)?.ok_or(ConsoleError::unauthorized("uninitialized"))?;
                database::throttle(&tx, "login", MAX_LOGIN_ATTEMPTS, now)?;
                PasswordCheck::Login(stored)
            }
            PasswordAction::Change => {
                require_session(&tx, session, now)?;
                database::throttle(&tx, "password_change", MAX_LOGIN_ATTEMPTS, now)?;
                let stored =
                    stored_password(&tx)?.ok_or(ConsoleError::forbidden("invalid_password"))?;
                PasswordCheck::Change(stored)
            }
        };
        // Invalid input and failed verifications still consume the attempt.
        tx.commit()?;
        drop(db);
        Ok(check)
    }

    fn finish_password(
        &self,
        verified: Verified,
        session: &str,
        now: impl FnOnce() -> Result<u64>,
    ) -> Result<Reply> {
        let mut db = self.lock_db()?;
        let tx = db.transaction()?;
        let now = now()?;
        let initializing = matches!(verified, Verified::Initialize { .. });
        let invalidated_sessions = match verified {
            Verified::Initialize { hash } => {
                if tx.execute(
                    "INSERT INTO console_owner VALUES(1,?1) ON CONFLICT(id) DO NOTHING",
                    [hash],
                )? == 0
                {
                    return Err(ConsoleError::forbidden("initialization_consumed").into());
                }
                None
            }
            Verified::Login { expected } => {
                if stored_password(&tx)?.as_ref() != Some(&expected) {
                    return Err(ConsoleError::unauthorized("invalid_password").into());
                }
                None
            }
            Verified::Change { expected, hash } => {
                require_session(&tx, session, now)?;
                if tx.execute(
                    "UPDATE console_owner SET password=?1 WHERE id=1 AND password=?2",
                    params![hash, expected],
                )? == 0
                {
                    return Err(ConsoleError::forbidden("invalid_password").into());
                }
                Some(tx.execute("DELETE FROM console_sessions", [])?)
            }
        };
        let reply = sessions::sign_in(&tx, now)?;
        tx.commit()?;
        drop(db);
        if let Some(invalidated_sessions) = invalidated_sessions {
            tracing::info!(
                event = "node_administrator_password_changed",
                invalidated_sessions
            );
        } else if initializing {
            tracing::info!(event = "node_administrator_initialized");
        }
        Ok(reply)
    }
}
