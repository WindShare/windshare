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
use std::sync::Arc;
use tokio::sync::{Mutex as AsyncMutex, OwnedMutexGuard};
use tokio_util::sync::CancellationToken;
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

#[derive(Clone, Copy)]
struct ValidatedPassword<'a>(&'a str);

impl<'a> ValidatedPassword<'a> {
    fn parse(password: &'a str) -> Result<Self> {
        if !(MIN_PASSWORD..=MAX_PASSWORD).contains(&password.len()) {
            return Err(invalid().into());
        }
        Ok(Self(password))
    }

    const fn as_bytes(&self) -> &'a [u8] {
        self.0.as_bytes()
    }
}

enum PreparedPassword<'a> {
    Initialize {
        new_password: ValidatedPassword<'a>,
    },
    Login {
        stored_hash: String,
        password: &'a str,
    },
    Change {
        stored_hash: String,
        current: &'a str,
        next: ValidatedPassword<'a>,
    },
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

impl ComputedPassword {
    const fn action(&self) -> PasswordAction {
        match self {
            Self::Initialize { .. } => PasswordAction::Initialize,
            Self::Login { .. } => PasswordAction::Login,
            Self::Change { .. } => PasswordAction::Change,
        }
    }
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

fn hash_password(password: ValidatedPassword<'_>) -> Result<String> {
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

impl PreparedPassword<'_> {
    fn compute(self) -> Result<ComputedPassword> {
        match self {
            Self::Initialize { new_password } => Ok(ComputedPassword::Initialize {
                new_hash: hash_password(new_password)?,
            }),
            Self::Login {
                stored_hash,
                password,
            } => {
                if !matches_password(&stored_hash, password) {
                    return Err(ConsoleError::unauthorized("invalid_password").into());
                }
                Ok(ComputedPassword::Login {
                    expected_hash: stored_hash,
                })
            }
            Self::Change {
                stored_hash,
                current,
                next,
            } => {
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
    caller: &CancellationToken,
    action: PasswordAction,
    phase: &'static str,
) -> Result<()> {
    if caller.is_cancelled() {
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

pub(super) struct PasswordRequest<'a> {
    pub(super) action: PasswordAction,
    pub(super) body: &'a Value,
    pub(super) session: &'a str,
    pub(super) caller: &'a CancellationToken,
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
        let caller = CancellationToken::new();
        let _cancel = caller.clone().drop_guard();
        let console = self.clone();
        tokio::task::spawn_blocking(move || {
            let request = PasswordRequest {
                action,
                body: &body,
                session: &session,
                caller: &caller,
            };
            console.password_request(&permit, &request, now_ms)
        })
        .await?
    }

    pub(super) fn password_request(
        &self,
        permit: &PasswordPermit,
        request: &PasswordRequest<'_>,
        now: impl Fn() -> Result<u64>,
    ) -> Result<Reply> {
        self.password_request_with(permit, request, now, PreparedPassword::compute)
    }

    fn password_request_with<'a>(
        &self,
        _permit: &PasswordPermit,
        request: &PasswordRequest<'a>,
        now: impl Fn() -> Result<u64>,
        compute: impl FnOnce(PreparedPassword<'a>) -> Result<ComputedPassword>,
    ) -> Result<Reply> {
        let mut phase = "begin";
        let result = self
            .begin_password(request, &now)
            .and_then(|prepared| {
                ensure_caller_active(request.caller, request.action, phase)?;
                phase = "compute";
                let computed = compute(prepared)?;
                ensure_caller_active(request.caller, request.action, phase)?;
                Ok(computed)
            })
            .and_then(|computed| {
                phase = "finish";
                self.finish_password(computed, request.session, now, request.caller)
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
            path = request.action.path(),
            action = ?request.action,
            phase,
            status = reply.status.as_u16(),
            ?error,
        );
        Ok(reply)
    }

    fn begin_password<'a>(
        &self,
        request: &PasswordRequest<'a>,
        now: impl FnOnce() -> Result<u64>,
    ) -> Result<PreparedPassword<'a>> {
        enum Snapshot<'a> {
            Initialize(ValidatedPassword<'a>),
            Login(String),
            Change(String),
        }

        ensure_caller_active(request.caller, request.action, "begin")?;
        let mut db = self.lock_db()?;
        ensure_caller_active(request.caller, request.action, "begin")?;
        let tx = db.transaction()?;
        let now = now()?;
        database::cleanup(&tx, now)?;
        let snapshot = match request.action {
            PasswordAction::Initialize => {
                if sessions::initialized(&tx)?
                    || Digest::of(required_str(request.body, "token")?.as_bytes())
                        != self.0.bootstrap
                {
                    return Err(ConsoleError::forbidden("initialization_consumed").into());
                }
                Snapshot::Initialize(ValidatedPassword::parse(required_str(
                    request.body,
                    "password",
                )?)?)
            }
            PasswordAction::Login => {
                let stored_hash =
                    stored_password(&tx)?.ok_or(ConsoleError::unauthorized("uninitialized"))?;
                database::throttle(&tx, "login", MAX_LOGIN_ATTEMPTS, now)?;
                Snapshot::Login(stored_hash)
            }
            PasswordAction::Change => {
                require_session(&tx, request.session, now)?;
                database::throttle(&tx, "password_change", MAX_LOGIN_ATTEMPTS, now)?;
                let stored_hash =
                    stored_password(&tx)?.ok_or(ConsoleError::forbidden("invalid_password"))?;
                Snapshot::Change(stored_hash)
            }
        };
        // Invalid input and failed verifications still consume the attempt.
        tx.commit()?;
        drop(db);
        match snapshot {
            Snapshot::Initialize(new_password) => Ok(PreparedPassword::Initialize { new_password }),
            Snapshot::Login(stored_hash) => Ok(PreparedPassword::Login {
                stored_hash,
                password: required_str(request.body, "password")?,
            }),
            Snapshot::Change(stored_hash) => Ok(PreparedPassword::Change {
                stored_hash,
                current: required_str(request.body, "current_password")?,
                next: ValidatedPassword::parse(required_str(request.body, "new_password")?)?,
            }),
        }
    }

    fn finish_password(
        &self,
        computed: ComputedPassword,
        session: &str,
        now: impl FnOnce() -> Result<u64>,
        caller: &CancellationToken,
    ) -> Result<Reply> {
        let action = computed.action();
        ensure_caller_active(caller, action, "finish")?;
        let mut db = self.lock_db()?;
        ensure_caller_active(caller, action, "finish")?;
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
