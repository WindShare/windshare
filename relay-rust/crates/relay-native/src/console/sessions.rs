use super::{
    Console, Digest, Reply, Result,
    database::Management,
    limits::{Limiter, Operation},
    random,
};
use anyhow::anyhow;
use argon2::{
    Argon2,
    password_hash::{PasswordHash, PasswordHasher, PasswordVerifier, SaltString},
};
use rusqlite::{Connection, OptionalExtension, params};
use serde_json::{Value, json};
use windshare_relay_console::{
    ADMIN_SESSION_LIFETIME_MS,
    http::{ConsoleError, required_str},
    text_id,
};

const MIN_PASSWORD: usize = 12;
const MAX_PASSWORD: usize = 256;

const fn invalid() -> ConsoleError {
    ConsoleError::bad_request("invalid_request")
}

pub(super) fn initialized(db: &Connection) -> Result<bool> {
    Ok(
        db.query_row("SELECT EXISTS(SELECT 1 FROM console_owner)", [], |r| {
            r.get(0)
        })?,
    )
}

pub(super) fn authenticated(db: &Connection, session: &str, now: u64) -> Result<bool> {
    if session.is_empty() {
        return Ok(false);
    }
    Ok(db.query_row(
        "SELECT EXISTS(SELECT 1 FROM console_sessions WHERE digest=?1 AND expires>?2)",
        params![
            Digest::of(session.as_bytes()).0.as_slice(),
            i64::try_from(now)?
        ],
        |r| r.get(0),
    )?)
}

fn stored_password(db: &Connection) -> Result<Option<String>> {
    Ok(db
        .query_row("SELECT password FROM console_owner WHERE id=1", [], |r| {
            r.get(0)
        })
        .optional()?)
}

fn sign_in(db: &Connection, now: u64) -> Result<Reply> {
    let secret = text_id(&random::<32>()?);
    db.execute(
        "INSERT INTO console_sessions VALUES(?1,?2)",
        params![
            Digest::of(secret.as_bytes()).0.as_slice(),
            i64::try_from(now.saturating_add(ADMIN_SESSION_LIFETIME_MS))?
        ],
    )?;
    Ok(Reply {
        cookie: Some(secret),
        ..Reply::ok(json!({"ok":true}))
    })
}

fn hash_password(password: &str) -> Result<String> {
    let salt =
        SaltString::encode_b64(&random::<16>()?).map_err(|e| anyhow!("password salt: {e}"))?;
    Ok(Argon2::default()
        .hash_password(password.as_bytes(), &salt)
        .map_err(|e| anyhow!("password hash: {e}"))?
        .to_string())
}

fn verify_password(stored: Option<&str>, password: &str) -> bool {
    password.len() <= MAX_PASSWORD
        && stored.is_some_and(|s| {
            PasswordHash::new(s).is_ok_and(|hash| {
                Argon2::default()
                    .verify_password(password.as_bytes(), &hash)
                    .is_ok()
            })
        })
}

impl Console {
    pub(super) fn prepare_initialize(&self, db: &Connection, body: &Value) -> Result<String> {
        if initialized(db)?
            || Digest::of(required_str(body, "token")?.as_bytes()) != self.0.bootstrap
        {
            return Err(ConsoleError::forbidden("initialization_consumed").into());
        }
        let password = required_str(body, "password")?;
        if !(MIN_PASSWORD..=MAX_PASSWORD).contains(&password.len()) {
            return Err(invalid().into());
        }
        Ok(password.to_owned())
    }

    pub(super) fn finish_initialize(&self, password: &str, now: u64) -> Result<Reply> {
        let hash = hash_password(password)?;
        self.with_tx(now, |tx| {
            if initialized(&tx.db)? {
                return Ok(Reply::from_console_error(ConsoleError::forbidden(
                    "initialization_consumed",
                )));
            }
            tx.db
                .execute("INSERT INTO console_owner VALUES(1,?1)", [hash])?;
            tracing::info!(event = "node_administrator_initialized");
            sign_in(&tx.db, tx.now())
        })
    }

    pub(super) fn prepare_login(
        tx: &Management<'_>,
        limiter: Limiter<'_>,
        body: &Value,
    ) -> Result<(String, Option<String>)> {
        // Reject malformed payloads before spending node/source login budget.
        let password = required_str(body, "password")?;
        limiter.throttle(&tx.db, Operation::Login, tx.now())?;
        Ok((password.to_owned(), stored_password(&tx.db)?))
    }

    pub(super) fn finish_login(
        &self,
        password: &str,
        stored_hash: Option<&str>,
        now: u64,
    ) -> Result<Reply> {
        if !verify_password(stored_hash, password) {
            return Ok(Reply::from_console_error(ConsoleError::unauthorized(
                "invalid_password",
            )));
        }
        self.with_tx(now, |tx| {
            // Reject if the owner rotated the password while Argon2 was running.
            if stored_password(&tx.db)?.as_deref() != stored_hash {
                return Ok(Reply::from_console_error(ConsoleError::unauthorized(
                    "invalid_password",
                )));
            }
            sign_in(&tx.db, tx.now())
        })
    }

    pub(super) fn prepare_password_change(
        tx: &Management<'_>,
        limiter: Limiter<'_>,
        body: &Value,
    ) -> Result<(String, String, Option<String>)> {
        let current = required_str(body, "current_password")?;
        let next = required_str(body, "new_password")?;
        if !(MIN_PASSWORD..=MAX_PASSWORD).contains(&next.len()) {
            return Err(invalid().into());
        }
        limiter.throttle(&tx.db, Operation::PasswordChange, tx.now())?;
        Ok((
            current.to_owned(),
            next.to_owned(),
            stored_password(&tx.db)?,
        ))
    }

    pub(super) fn finish_password_change(
        &self,
        session: &str,
        current: &str,
        next: &str,
        stored_hash: Option<&str>,
        now: u64,
    ) -> Result<Reply> {
        if !verify_password(stored_hash, current) {
            return Ok(Reply::from_console_error(ConsoleError::forbidden(
                "invalid_password",
            )));
        }
        let hash = hash_password(next)?;
        self.with_tx(now, |tx| {
            if !authenticated(&tx.db, session, tx.now())? {
                return Ok(Reply::from_console_error(ConsoleError::unauthorized(
                    "login_required",
                )));
            }
            if stored_password(&tx.db)?.as_deref() != stored_hash {
                return Ok(Reply::from_console_error(ConsoleError::forbidden(
                    "invalid_password",
                )));
            }
            tx.db
                .execute("UPDATE console_owner SET password=?1 WHERE id=1", [hash])?;
            let invalidated = tx.db.execute("DELETE FROM console_sessions", [])?;
            tracing::info!(
                event = "node_administrator_password_changed",
                invalidated_sessions = invalidated
            );
            sign_in(&tx.db, tx.now())
        })
    }

    pub(super) fn logout(db: &Connection, session: &str) -> Result<Reply> {
        db.execute(
            "DELETE FROM console_sessions WHERE digest=?1",
            [Digest::of(session.as_bytes()).0.as_slice()],
        )?;
        Ok(Reply {
            cookie: Some(String::new()),
            ..Reply::ok(json!({"ok":true}))
        })
    }
}
