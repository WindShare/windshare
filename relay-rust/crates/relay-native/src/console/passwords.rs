//! Public login requests shed overload against `PasswordBudget` before entering
//! `spawn_blocking` or SQLite; privileged password endpoints authenticate first
//! so unauthenticated traffic cannot occupy the privileged lane. All password
//! endpoints validate and charge attempt limits inside a short SQLite
//! transaction, acquire bounded Argon2 compute permits asynchronously outside
//! SQLite, and recheck state before committing. Because non-password endpoints
//! run concurrently without waiting on Argon2, sessions or passwords can change
//! during calculation and are verified again before commit.
#[cfg(test)]
#[path = "passwords_tests.rs"]
mod tests;

use super::{
    ClientSource, Console, Digest, Reply, Result, database,
    limits::{AdmittedPasswordWork, Limiter, Operation, PasswordHashSlot, PasswordLane},
    now_ms, random, sessions,
};
use anyhow::anyhow;
use argon2::{
    Argon2,
    password_hash::{PasswordHash, PasswordHasher, PasswordVerifier, SaltString},
};
use rusqlite::{Connection, OptionalExtension, params};
use serde_json::Value;
use tokio_util::sync::CancellationToken;
use windshare_relay_console::http::{ConsoleError, required_str};

const MIN_PASSWORD: usize = 12;
const MAX_PASSWORD: usize = 256;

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

    const fn operation(self) -> &'static str {
        match self {
            Self::Initialize => "initialize",
            Self::Login => "login",
            Self::Change => "password_change",
        }
    }
}

/// Admission token authorizing a password endpoint to enter `begin_password`.
///
/// Encoding the public pre-admission permit in this enum makes it impossible to
/// run login DB preparation without first shedding overload lock-free, while
/// keeping privileged endpoints authenticated before acquiring their lane.
pub(super) struct PasswordEntry(EntryKind);

enum EntryKind {
    Initialize,
    Login(AdmittedPasswordWork),
    Change,
}

impl PasswordEntry {
    const fn action(&self) -> PasswordAction {
        match self.0 {
            EntryKind::Initialize => PasswordAction::Initialize,
            EntryKind::Login(_) => PasswordAction::Login,
            EntryKind::Change => PasswordAction::Change,
        }
    }
}

pub(super) struct ValidatedPassword(String);

impl ValidatedPassword {
    fn parse(password: &str) -> Result<Self> {
        if !(MIN_PASSWORD..=MAX_PASSWORD).contains(&password.len()) {
            return Err(invalid().into());
        }
        Ok(Self(password.to_owned()))
    }

    const fn as_bytes(&self) -> &[u8] {
        self.0.as_bytes()
    }
}

pub(super) enum PreparedPassword {
    Initialize {
        new_password: ValidatedPassword,
    },
    Login {
        stored_hash: String,
        password: String,
    },
    Change {
        stored_hash: String,
        current: String,
        next: ValidatedPassword,
    },
}

pub(super) struct AdmittedPassword {
    pub(super) admitted: AdmittedPasswordWork,
    pub(super) prepared: PreparedPassword,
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

fn hash_password(password: &ValidatedPassword) -> Result<String> {
    let salt =
        SaltString::encode_b64(&random::<16>()?).map_err(|e| anyhow!("password salt: {e}"))?;
    Ok(Argon2::default()
        .hash_password(password.as_bytes(), &salt)
        .map_err(|e| anyhow!("password hash: {e}"))?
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
    fn compute(self) -> Result<ComputedPassword> {
        match self {
            Self::Initialize { new_password } => Ok(ComputedPassword::Initialize {
                new_hash: hash_password(&new_password)?,
            }),
            Self::Login {
                stored_hash,
                password,
            } => {
                if !matches_password(&stored_hash, &password) {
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
                if !matches_password(&stored_hash, &current) {
                    return Err(ConsoleError::forbidden("invalid_password").into());
                }
                Ok(ComputedPassword::Change {
                    previous_hash: stored_hash,
                    new_hash: hash_password(&next)?,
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

fn resolve_password_reply(
    action: PasswordAction,
    phase: &'static str,
    result: Result<Reply>,
) -> Result<Reply> {
    let (phase, reply) = match result {
        Ok(reply) => ("done", reply),
        Err(error) => (
            phase,
            Reply::from_console_error(error.downcast::<ConsoleError>()?),
        ),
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

pub(super) struct PasswordInput<'a> {
    pub(super) body: &'a Value,
    pub(super) session: &'a str,
    pub(super) source: &'a ClientSource,
    pub(super) caller: &'a CancellationToken,
}

struct Completion<'a> {
    action: PasswordAction,
    session: &'a str,
    caller: &'a CancellationToken,
}

impl Console {
    pub(super) fn admit_password(
        &self,
        action: PasswordAction,
    ) -> std::result::Result<PasswordEntry, ConsoleError> {
        let kind = match action {
            // Privileged actions authenticate inside SQLite before claiming
            // privileged slots so unauthenticated traffic cannot starve admins.
            PasswordAction::Initialize => EntryKind::Initialize,
            PasswordAction::Change => EntryKind::Change,
            // Shed unauthenticated login floods lock-free before spawn_blocking
            // or contending on the shared console SQLite mutex.
            PasswordAction::Login => EntryKind::Login(
                self.0
                    .password_budget
                    .try_admit(PasswordLane::Public, action.operation())?,
            ),
        };
        Ok(PasswordEntry(kind))
    }

    pub(super) async fn run_password(
        &self,
        action: PasswordAction,
        body: Value,
        session: String,
        source: ClientSource,
    ) -> Result<Reply> {
        self.run_password_with_clock(action, body, session, source, now_ms)
            .await
    }

    pub(super) async fn run_password_with_clock<F>(
        &self,
        action: PasswordAction,
        body: Value,
        session: String,
        source: ClientSource,
        now: F,
    ) -> Result<Reply>
    where
        F: Fn() -> Result<u64> + Send + Sync + Clone + 'static,
    {
        let entry = match self.admit_password(action) {
            Ok(entry) => entry,
            Err(error) => return resolve_password_reply(action, "begin", Err(error.into())),
        };
        let caller = CancellationToken::new();
        let _cancel = caller.clone().drop_guard();
        let console = self.clone();
        let begin_session = session.clone();
        let begin_caller = caller.clone();
        let begin_now = now.clone();
        let begin = tokio::task::spawn_blocking(move || {
            let input = PasswordInput {
                body: &body,
                session: &begin_session,
                source: &source,
                caller: &begin_caller,
            };
            console.begin_password(entry, &input, begin_now)
        })
        .await?;
        let AdmittedPassword { admitted, prepared } = match begin {
            Ok(admitted) => admitted,
            Err(error) => return resolve_password_reply(action, "begin", Err(error)),
        };
        // Wait asynchronously for a compute slot so client disconnect or
        // HTTP timeout cancels queued requests without occupying blocking threads.
        let slot = admitted.acquire().await;
        let console = self.clone();
        tokio::task::spawn_blocking(move || {
            let completion = Completion {
                action,
                session: &session,
                caller: &caller,
            };
            console.complete_password(&completion, prepared, slot, now, PreparedPassword::compute)
        })
        .await?
    }

    #[cfg(test)]
    pub(super) fn password_request(
        &self,
        action: PasswordAction,
        input: &PasswordInput<'_>,
        now: impl Fn() -> Result<u64>,
    ) -> Result<Reply> {
        self.password_request_with(action, input, now, PreparedPassword::compute)
    }

    #[cfg(test)]
    fn password_request_with(
        &self,
        action: PasswordAction,
        input: &PasswordInput<'_>,
        now: impl Fn() -> Result<u64>,
        compute: impl FnOnce(PreparedPassword) -> Result<ComputedPassword>,
    ) -> Result<Reply> {
        ensure_caller_active(input.caller, action, "begin")?;
        let entry = match self.admit_password(action) {
            Ok(entry) => entry,
            Err(error) => return resolve_password_reply(action, "begin", Err(error.into())),
        };
        let AdmittedPassword { admitted, prepared } = match self.begin_password(entry, input, &now)
        {
            Ok(admitted) => admitted,
            Err(error) => return resolve_password_reply(action, "begin", Err(error)),
        };
        let slot = match admitted.try_acquire_sync(action.operation()) {
            Ok(slot) => slot,
            Err(error) => {
                return resolve_password_reply(action, "begin", Err(error.into()));
            }
        };
        let completion = Completion {
            action,
            session: input.session,
            caller: input.caller,
        };
        self.complete_password(&completion, prepared, slot, now, compute)
    }

    #[cfg(test)]
    pub(super) fn complete_password_for_test(
        &self,
        action: PasswordAction,
        prepared: PreparedPassword,
        slot: PasswordHashSlot,
        session: &str,
        now: impl Fn() -> Result<u64>,
        caller: &CancellationToken,
    ) -> Result<Reply> {
        let completion = Completion {
            action,
            session,
            caller,
        };
        self.complete_password(&completion, prepared, slot, now, PreparedPassword::compute)
    }

    fn complete_password(
        &self,
        completion: &Completion<'_>,
        prepared: PreparedPassword,
        slot: PasswordHashSlot,
        now: impl Fn() -> Result<u64>,
        compute: impl FnOnce(PreparedPassword) -> Result<ComputedPassword>,
    ) -> Result<Reply> {
        let mut phase = "compute";
        let result = (|| -> Result<Reply> {
            ensure_caller_active(completion.caller, completion.action, phase)?;
            let (computed, in_flight) = slot.run(|| compute(prepared));
            ensure_caller_active(completion.caller, completion.action, phase)?;
            let computed = computed?;
            phase = "finish";
            let reply =
                self.finish_password(computed, completion.session, now, completion.caller)?;
            drop(in_flight);
            Ok(reply)
        })();
        resolve_password_reply(completion.action, phase, result)
    }

    pub(super) fn begin_password(
        &self,
        entry: PasswordEntry,
        input: &PasswordInput<'_>,
        now: impl FnOnce() -> Result<u64>,
    ) -> Result<AdmittedPassword> {
        let action = entry.action();
        ensure_caller_active(input.caller, action, "begin")?;
        let mut db = self.lock_db()?;
        ensure_caller_active(input.caller, action, "begin")?;
        let tx = db.transaction()?;
        let now = now()?;
        database::cleanup(&tx, now)?;
        let limiter = Limiter {
            source: input.source,
            key: &self.0.source_key,
        };
        let admitted_password = match entry.0 {
            EntryKind::Initialize => {
                if sessions::initialized(&tx)?
                    || Digest::of(required_str(input.body, "token")?.as_bytes()) != self.0.bootstrap
                {
                    return Err(ConsoleError::forbidden("initialization_consumed").into());
                }
                let new_password = ValidatedPassword::parse(required_str(input.body, "password")?)?;
                let admitted = self
                    .0
                    .password_budget
                    .try_admit(PasswordLane::Privileged, action.operation())?;
                AdmittedPassword {
                    admitted,
                    prepared: PreparedPassword::Initialize { new_password },
                }
            }
            EntryKind::Login(admitted) => {
                let Some(stored_hash) = stored_password(&tx)? else {
                    return Err(ConsoleError::unauthorized("uninitialized").into());
                };
                // Reject malformed payloads before checking source headers or login limits.
                let password = required_str(input.body, "password")?;
                let charge = limiter.prepare(&tx, Operation::Login, now)?;
                // Charge oversized passwords without occupying an Argon2 compute slot.
                if password.len() > MAX_PASSWORD {
                    charge.commit(&tx)?;
                    tx.commit()?;
                    return Err(ConsoleError::unauthorized("invalid_password").into());
                }
                charge.commit(&tx)?;
                AdmittedPassword {
                    admitted,
                    prepared: PreparedPassword::Login {
                        stored_hash,
                        password: password.to_owned(),
                    },
                }
            }
            EntryKind::Change => {
                require_session(&tx, input.session, now)?;
                let current = required_str(input.body, "current_password")?;
                let next = ValidatedPassword::parse(required_str(input.body, "new_password")?)?;
                let charge = limiter.prepare(&tx, Operation::PasswordChange, now)?;
                let Some(stored_hash) =
                    stored_password(&tx)?.filter(|_| current.len() <= MAX_PASSWORD)
                else {
                    charge.commit(&tx)?;
                    tx.commit()?;
                    return Err(ConsoleError::forbidden("invalid_password").into());
                };
                let admitted = self
                    .0
                    .password_budget
                    .try_admit(PasswordLane::Privileged, action.operation())?;
                charge.commit(&tx)?;
                AdmittedPassword {
                    admitted,
                    prepared: PreparedPassword::Change {
                        stored_hash,
                        current: current.to_owned(),
                        next,
                    },
                }
            }
        };
        // If commit fails, `admitted_password` drops and releases its in-flight permit.
        tx.commit()?;
        drop(db);
        Ok(admitted_password)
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
