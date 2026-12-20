use super::{
    Console, Digest, Reply, Result,
    database::Management,
    limits::{Limiter, Operation, PasswordHashSlot},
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

pub(super) enum PasswordWork {
    Initialize {
        password: String,
    },
    Login {
        password: String,
        stored_hash: String,
    },
    ChangePassword {
        session: String,
        current: String,
        next: String,
        stored_hash: String,
    },
}

impl PasswordWork {
    pub(super) const fn operation(&self) -> &'static str {
        match self {
            Self::Initialize { .. } => "initialize",
            Self::Login { .. } => "login",
            Self::ChangePassword { .. } => "password_change",
        }
    }
}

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

fn verify_password(stored: &str, password: &str) -> bool {
    password.len() <= MAX_PASSWORD
        && PasswordHash::new(stored).is_ok_and(|hash| {
            Argon2::default()
                .verify_password(password.as_bytes(), &hash)
                .is_ok()
        })
}

impl Console {
    pub(super) fn prepare_initialize(&self, db: &Connection, body: &Value) -> Result<PasswordWork> {
        if initialized(db)?
            || Digest::of(required_str(body, "token")?.as_bytes()) != self.0.bootstrap
        {
            return Err(ConsoleError::forbidden("initialization_consumed").into());
        }
        let password = required_str(body, "password")?;
        if !(MIN_PASSWORD..=MAX_PASSWORD).contains(&password.len()) {
            return Err(invalid().into());
        }
        Ok(PasswordWork::Initialize {
            password: password.to_owned(),
        })
    }

    pub(super) fn prepare_login(
        tx: &Management<'_>,
        limiter: Limiter<'_>,
        body: &Value,
    ) -> Result<PasswordWork> {
        // Reject malformed payloads before spending node/source login budget.
        let password = required_str(body, "password")?;
        limiter.throttle(&tx.db, Operation::Login, tx.now())?;
        // Reject oversized passwords or missing hashes before spending an Argon2 slot.
        if password.len() > MAX_PASSWORD {
            return Err(ConsoleError::unauthorized("invalid_password").into());
        }
        let Some(stored_hash) = stored_password(&tx.db)? else {
            return Err(ConsoleError::unauthorized("invalid_password").into());
        };
        Ok(PasswordWork::Login {
            password: password.to_owned(),
            stored_hash,
        })
    }

    pub(super) fn prepare_password_change(
        tx: &Management<'_>,
        limiter: Limiter<'_>,
        session: &str,
        body: &Value,
    ) -> Result<PasswordWork> {
        let current = required_str(body, "current_password")?;
        let next = required_str(body, "new_password")?;
        if !(MIN_PASSWORD..=MAX_PASSWORD).contains(&next.len()) {
            return Err(invalid().into());
        }
        limiter.throttle(&tx.db, Operation::PasswordChange, tx.now())?;
        if current.len() > MAX_PASSWORD {
            return Err(ConsoleError::forbidden("invalid_password").into());
        }
        let Some(stored_hash) = stored_password(&tx.db)? else {
            return Err(ConsoleError::forbidden("invalid_password").into());
        };
        Ok(PasswordWork::ChangePassword {
            session: session.to_owned(),
            current: current.to_owned(),
            next: next.to_owned(),
            stored_hash,
        })
    }

    pub(super) fn finish_password_work(
        &self,
        work: PasswordWork,
        slot: PasswordHashSlot,
        now: u64,
    ) -> Result<Reply> {
        match work {
            PasswordWork::Initialize { password } => self.finish_initialize(&password, slot, now),
            PasswordWork::Login {
                password,
                stored_hash,
            } => self.finish_login(&password, &stored_hash, slot, now),
            PasswordWork::ChangePassword {
                session,
                current,
                next,
                stored_hash,
            } => self.finish_password_change(&session, &current, &next, &stored_hash, slot, now),
        }
    }

    fn finish_initialize(&self, password: &str, slot: PasswordHashSlot, now: u64) -> Result<Reply> {
        let (hash, in_flight) = slot.run(|| hash_password(password));
        let hash = hash?;
        let reply = self.with_tx(now, |tx| {
            if initialized(&tx.db)? {
                return Ok(Reply::from_console_error(ConsoleError::forbidden(
                    "initialization_consumed",
                )));
            }
            tx.db
                .execute("INSERT INTO console_owner VALUES(1,?1)", [hash])?;
            tracing::info!(event = "node_administrator_initialized");
            sign_in(&tx.db, tx.now())
        })?;
        drop(in_flight);
        Ok(reply)
    }

    fn finish_login(
        &self,
        password: &str,
        stored_hash: &str,
        slot: PasswordHashSlot,
        now: u64,
    ) -> Result<Reply> {
        let (matched, in_flight) = slot.run(|| verify_password(stored_hash, password));
        if !matched {
            drop(in_flight);
            return Ok(Reply::from_console_error(ConsoleError::unauthorized(
                "invalid_password",
            )));
        }
        let reply = self.with_tx(now, |tx| {
            // Reject if the owner rotated the password while Argon2 was running.
            if stored_password(&tx.db)?.as_deref() != Some(stored_hash) {
                return Ok(Reply::from_console_error(ConsoleError::unauthorized(
                    "invalid_password",
                )));
            }
            sign_in(&tx.db, tx.now())
        })?;
        drop(in_flight);
        Ok(reply)
    }

    fn finish_password_change(
        &self,
        session: &str,
        current: &str,
        next: &str,
        stored_hash: &str,
        slot: PasswordHashSlot,
        now: u64,
    ) -> Result<Reply> {
        let (hash, in_flight) = slot.run(|| {
            if !verify_password(stored_hash, current) {
                return Ok(None);
            }
            hash_password(next).map(Some)
        });
        let Some(hash) = hash? else {
            drop(in_flight);
            return Ok(Reply::from_console_error(ConsoleError::forbidden(
                "invalid_password",
            )));
        };
        let reply = self.with_tx(now, |tx| {
            if !authenticated(&tx.db, session, tx.now())? {
                return Ok(Reply::from_console_error(ConsoleError::unauthorized(
                    "login_required",
                )));
            }
            if stored_password(&tx.db)?.as_deref() != Some(stored_hash) {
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
        })?;
        drop(in_flight);
        Ok(reply)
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
