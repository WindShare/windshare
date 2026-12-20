//! Password operations serialize via `PasswordGate` before spawning a blocking
//! worker, while Argon2 runs outside SQLite transactions. Because non-password
//! endpoints do not take this gate, a session can still be logged out or expire
//! during calculation and must be rechecked before commit.
#[cfg(test)]
#[path = "passwords_tests.rs"]
mod tests;

use super::{Console, Digest, Reply, Result, database, now_ms, random, sessions};
use anyhow::anyhow;
use argon2::{
    Argon2,
    password_hash::{PasswordHash, PasswordHasher, PasswordVerifier, SaltString},
};
use rusqlite::{Connection, OptionalExtension, params};
use serde_json::Value;
use std::sync::{
    Arc,
    atomic::{AtomicBool, Ordering},
};
use tokio::sync::{Mutex as AsyncMutex, OwnedMutexGuard};
use windshare_relay_console::http::{ConsoleError, required_str};

const MIN_PASSWORD: usize = 12;
const MAX_PASSWORD: usize = 256;
const MAX_LOGIN_ATTEMPTS: u32 = 12;

#[derive(Default)]
pub(super) struct PasswordGate(Arc<AsyncMutex<()>>);

pub(super) struct PasswordPermit {
    _guard: OwnedMutexGuard<()>,
}

impl PasswordGate {
    async fn acquire(&self) -> PasswordPermit {
        PasswordPermit {
            _guard: Arc::clone(&self.0).lock_owned().await,
        }
    }

    #[cfg(test)]
    pub(super) fn try_acquire(&self) -> Option<PasswordPermit> {
        Arc::clone(&self.0)
            .try_lock_owned()
            .ok()
            .map(|guard| PasswordPermit { _guard: guard })
    }

    #[cfg(test)]
    pub(super) async fn acquire_for_test(&self) -> PasswordPermit {
        self.acquire().await
    }
}

pub(super) struct CallerState {
    abandoned: AtomicBool,
}

impl CallerState {
    pub(super) const fn active() -> Self {
        Self {
            abandoned: AtomicBool::new(false),
        }
    }

    fn is_abandoned(&self) -> bool {
        self.abandoned.load(Ordering::Acquire)
    }

    fn abandon(&self) {
        self.abandoned.store(true, Ordering::Release);
    }
}

struct AbandonOnDrop(Arc<CallerState>);

impl Drop for AbandonOnDrop {
    fn drop(&mut self) {
        self.0.abandon();
    }
}

#[derive(Clone, Copy, Debug)]
pub(super) enum PasswordAction {
    Initialize,
    Login,
    Change,
}

impl PasswordAction {
    const fn path(self) -> &'static str {
        match self {
            Self::Initialize => "/api/initialize",
            Self::Login => "/api/login",
            Self::Change => "/api/password",
        }
    }
}

enum PreparedPassword {
    Initialize,
    Login { stored_hash: String },
    Change { stored_hash: String },
}

enum ComputedPassword {
    Initialize {
        new_hash: String,
    },
    Login {
        expected_hash: String,
    },
    Change {
        previous_hash: String,
        new_hash: String,
    },
}

const fn invalid() -> ConsoleError {
    ConsoleError::bad_request("invalid_request")
}

fn validate_new_password(password: &str) -> Result<()> {
    if !(MIN_PASSWORD..=MAX_PASSWORD).contains(&password.len()) {
        return Err(invalid().into());
    }
    Ok(())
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
    validate_new_password(password)?;
    let salt = SaltString::encode_b64(&random::<16>()?).map_err(|_| invalid())?;
    Ok(Argon2::default()
        .hash_password(password.as_bytes(), &salt)
        .map_err(|_| invalid())?
        .to_string())
}

fn matches_password(stored_hash: &str, password: &str) -> bool {
    password.len() <= MAX_PASSWORD
        && PasswordHash::new(stored_hash).is_ok_and(|hash| {
            Argon2::default()
                .verify_password(password.as_bytes(), &hash)
                .is_ok()
        })
}

impl PreparedPassword {
    fn compute(self, body: &Value) -> Result<ComputedPassword> {
        match self {
            Self::Initialize => Ok(ComputedPassword::Initialize {
                new_hash: hash_password(required_str(body, "password")?)?,
            }),
            Self::Login { stored_hash } => {
                if !matches_password(&stored_hash, required_str(body, "password")?) {
                    return Err(ConsoleError::unauthorized("invalid_password").into());
                }
                Ok(ComputedPassword::Login {
                    expected_hash: stored_hash,
                })
            }
            Self::Change { stored_hash } => {
                let current = required_str(body, "current_password")?;
                let next = required_str(body, "new_password")?;
                validate_new_password(next)?;
                if !matches_password(&stored_hash, current) {
                    return Err(ConsoleError::forbidden("invalid_password").into());
                }
                Ok(ComputedPassword::Change {
                    previous_hash: stored_hash,
                    new_hash: hash_password(next)?,
                })
            }
        }
    }
}

fn ensure_caller_active(
    caller: &CallerState,
    action: PasswordAction,
    phase: &'static str,
) -> Result<()> {
    if caller.is_abandoned() {
        tracing::debug!(
            event = "node_console_password_abandoned",
            path = action.path(),
            ?action,
            phase
        );
        return Err(anyhow!("password request abandoned during {phase}"));
    }
    Ok(())
}

impl Console {
    pub(super) async fn run_password(
        &self,
        action: PasswordAction,
        body: Value,
        session: String,
    ) -> Result<Reply> {
        // Wait without occupying a blocking thread. The worker must keep the permit
        // even if the HTTP deadline drops its JoinHandle during an Argon2 call.
        let permit = self.0.password_gate.acquire().await;
        let caller = Arc::new(CallerState::active());
        let _abandon = AbandonOnDrop(Arc::clone(&caller));
        let console = self.clone();
        tokio::task::spawn_blocking(move || {
            console.password_request(&permit, action, &body, &session, now_ms, &caller)
        })
        .await?
    }

    pub(super) fn password_request(
        &self,
        _permit: &PasswordPermit,
        action: PasswordAction,
        body: &Value,
        session: &str,
        now: impl Fn() -> Result<u64>,
        caller: &CallerState,
    ) -> Result<Reply> {
        let mut phase = "begin";
        let result = self
            .begin_password(action, body, session, &now)
            .and_then(|prepared| {
                phase = "compute";
                ensure_caller_active(caller, action, phase)?;
                prepared.compute(body)
            })
            .and_then(|computed| {
                phase = "finish";
                ensure_caller_active(caller, action, phase)?;
                self.finish_password(computed, session, now)
            });
        let reply = match result {
            Ok(reply) => {
                phase = "done";
                reply
            }
            Err(error) => Reply::from_console_error(error.downcast::<ConsoleError>()?),
        };
        let error = reply.body.get("error").and_then(Value::as_str);
        tracing::debug!(
            event = "node_console_request",
            path = action.path(),
            ?action,
            phase,
            status = reply.status.as_u16(),
            ?error,
        );
        Ok(reply)
    }

    fn begin_password(
        &self,
        action: PasswordAction,
        body: &Value,
        session: &str,
        now: impl FnOnce() -> Result<u64>,
    ) -> Result<PreparedPassword> {
        let mut db = self.lock_db()?;
        let tx = db.transaction()?;
        let now = now()?;
        database::cleanup(&tx, now)?;
        let prepared = match action {
            PasswordAction::Initialize => {
                if sessions::initialized(&tx)?
                    || Digest::of(required_str(body, "token")?.as_bytes()) != self.0.bootstrap
                {
                    return Err(ConsoleError::forbidden("initialization_consumed").into());
                }
                validate_new_password(required_str(body, "password")?)?;
                PreparedPassword::Initialize
            }
            PasswordAction::Login => {
                let stored_hash =
                    stored_password(&tx)?.ok_or(ConsoleError::unauthorized("uninitialized"))?;
                database::throttle(&tx, "login", MAX_LOGIN_ATTEMPTS, now)?;
                PreparedPassword::Login { stored_hash }
            }
            PasswordAction::Change => {
                require_session(&tx, session, now)?;
                database::throttle(&tx, "password_change", MAX_LOGIN_ATTEMPTS, now)?;
                let stored_hash =
                    stored_password(&tx)?.ok_or(ConsoleError::forbidden("invalid_password"))?;
                PreparedPassword::Change { stored_hash }
            }
        };
        // Invalid input and failed verifications still consume the attempt.
        tx.commit()?;
        drop(db);
        Ok(prepared)
    }

    fn finish_password(
        &self,
        computed: ComputedPassword,
        session: &str,
        now: impl FnOnce() -> Result<u64>,
    ) -> Result<Reply> {
        let mut db = self.lock_db()?;
        let tx = db.transaction()?;
        let now = now()?;
        let initializing = matches!(computed, ComputedPassword::Initialize { .. });
        let invalidated_sessions = match computed {
            ComputedPassword::Initialize { new_hash } => {
                if tx.execute(
                    "INSERT INTO console_owner VALUES(1,?1) ON CONFLICT(id) DO NOTHING",
                    [new_hash],
                )? == 0
                {
                    tracing::info!(
                        event = "node_console_password_conflict",
                        action = ?PasswordAction::Initialize,
                        reason = "already_initialized"
                    );
                    return Err(ConsoleError::forbidden("initialization_consumed").into());
                }
                None
            }
            ComputedPassword::Login { expected_hash } => {
                if stored_password(&tx)?.as_ref() != Some(&expected_hash) {
                    tracing::info!(
                        event = "node_console_password_conflict",
                        action = ?PasswordAction::Login,
                        reason = "password_changed"
                    );
                    return Err(ConsoleError::unauthorized("invalid_password").into());
                }
                None
            }
            ComputedPassword::Change {
                previous_hash,
                new_hash,
            } => {
                if !sessions::authenticated(&tx, session, now)? {
                    tracing::info!(
                        event = "node_console_password_conflict",
                        action = ?PasswordAction::Change,
                        reason = "session_invalidated"
                    );
                    return Err(ConsoleError::unauthorized("login_required").into());
                }
                if tx.execute(
                    "UPDATE console_owner SET password=?1 WHERE id=1 AND password=?2",
                    params![new_hash, previous_hash],
                )? == 0
                {
                    tracing::info!(
                        event = "node_console_password_conflict",
                        action = ?PasswordAction::Change,
                        reason = "password_changed"
                    );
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
