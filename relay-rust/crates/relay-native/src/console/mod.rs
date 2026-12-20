//! One management transaction owns enrollment, installation receipts and revocation.
mod database;
mod device_login;
#[cfg(test)]
#[path = "device_login_tests.rs"]
mod device_login_tests;
mod devices;
mod http;
mod limits;
mod sessions;
#[cfg(test)]
#[path = "console_tests.rs"]
mod tests;

use crate::{
    Database, Endpoint,
    node::{Identity, access::Service},
};
use anyhow::{Result, anyhow};
use hyper::{Method, StatusCode};
pub use limits::ClientSource;
use rusqlite::Connection;
use serde_json::{Value, json};
use std::sync::{Arc, Mutex, MutexGuard};
use windshare_relay_access::Digest;
use windshare_relay_console::http::{ConsoleError, is_claimant_endpoint};

#[derive(Clone)]
pub struct Console(Arc<Inner>);
struct Inner {
    db: Mutex<Connection>,
    access: Service,
    origin: String,
    relay: String,
    owner: [u8; 16],
    node_key: ed25519_dalek::SigningKey,
    account_service: Option<crate::node::usage::Authority>,
    bootstrap: Digest,
    source_key: [u8; 32],
    password_budget: limits::PasswordBudget,
}

#[derive(Clone, Copy)]
struct Client<'a> {
    session: &'a str,
    source: &'a ClientSource,
}

enum Outcome<'a> {
    Reply(Reply),
    Password(sessions::PasswordWork),
    ViewContribution(&'a crate::node::Runtime),
    UpdateContribution(
        &'a crate::node::Runtime,
        crate::node::contribution::PolicyChanges,
    ),
}

enum Dispatch {
    Done(Reply),
    Password(sessions::PasswordWork),
}

struct Reply {
    status: StatusCode,
    body: Value,
    cookie: Option<String>,
}

impl Reply {
    const fn ok(body: Value) -> Self {
        Self {
            status: StatusCode::OK,
            body,
            cookie: None,
        }
    }
    fn error(status: StatusCode, code: &str) -> Self {
        Self {
            status,
            body: json!({"error": code}),
            cookie: None,
        }
    }
    fn from_console_error(error: ConsoleError) -> Self {
        Self {
            status: StatusCode::from_u16(error.status).unwrap_or(StatusCode::INTERNAL_SERVER_ERROR),
            body: error.body(),
            cookie: None,
        }
    }
}

fn random<const N: usize>() -> Result<[u8; N]> {
    let mut bytes = [0; N];
    getrandom::fill(&mut bytes).map_err(|e| anyhow!("console entropy: {e}"))?;
    Ok(bytes)
}

impl Console {
    pub(crate) fn open(
        endpoint: &Endpoint,
        store: &Database,
        access: Service,
        identity: &Identity,
        authority: Option<crate::node::usage::Authority>,
    ) -> Result<Option<Self>> {
        let url = url::Url::parse(endpoint.relay_url())?;
        let loopback = match url.host() {
            Some(url::Host::Domain("localhost")) => true,
            Some(url::Host::Ipv4(ip)) => ip.is_loopback(),
            Some(url::Host::Ipv6(ip)) => ip.is_loopback(),
            _ => false,
        };
        if url.scheme() != "https" && !loopback {
            return Ok(None);
        }
        let origin = url.origin().ascii_serialization();
        let db = store.console_connection()?;
        database::initialize(&db)?;
        access.restore_devices(database::keys(&db)?);
        let token = identity.initialization_token();
        if !sessions::initialized(&db)? {
            println!(
                "{}",
                json!({"event": "node_console_setup", "node_id": identity.id(), "url": format!("{origin}/#initialize={token}")})
            );
        }
        Ok(Some(Self(Arc::new(Inner {
            db: Mutex::new(db),
            access,
            origin,
            relay: endpoint.relay_url().to_owned(),
            owner: identity.owner().principal,
            node_key: identity.key(),
            account_service: authority,
            bootstrap: Digest::of(token.as_bytes()),
            source_key: identity.console_source_key(),
            password_budget: limits::PasswordBudget::new(),
        }))))
    }

    pub(crate) fn origin(&self) -> &str {
        &self.0.origin
    }

    fn lock_db(&self) -> Result<MutexGuard<'_, Connection>> {
        self.0
            .db
            .lock()
            .map_err(|_| anyhow!("console store poisoned"))
    }

    fn with_tx<T>(
        &self,
        now: u64,
        action: impl FnOnce(&mut database::Management<'_>) -> Result<T>,
    ) -> Result<T> {
        let mut db = self.lock_db()?;
        let mut tx = database::Management::begin(&mut db, now)?;
        let value = action(&mut tx)?;
        tx.commit()?;
        drop(db);
        Ok(value)
    }

    #[expect(
        clippy::too_many_arguments,
        reason = "internal route dispatcher inside one transaction"
    )]
    fn route_in_tx<'a>(
        &self,
        tx: &mut database::Management<'_>,
        limiter: limits::Limiter<'_>,
        method: &Method,
        path: &str,
        query: &str,
        body: &Value,
        session: &str,
        contribution: Option<&'a crate::node::Runtime>,
    ) -> Result<Outcome<'a>> {
        match (method, path) {
            (&Method::POST, "/api/initialize") => {
                self.prepare_initialize(&tx.db, body).map(Outcome::Password)
            }
            (&Method::GET, "/api/session") | (&Method::POST, "/api/login")
                if !sessions::initialized(&tx.db)? =>
            {
                Ok(Outcome::Reply(Reply::error(
                    StatusCode::UNAUTHORIZED,
                    "uninitialized",
                )))
            }
            (&Method::POST, "/api/login") => {
                Self::prepare_login(tx, limiter, body).map(Outcome::Password)
            }
            (&Method::POST, "/api/enrollments/account") => {
                self.approve_account(tx, body).map(Outcome::Reply)
            }
            (&Method::POST, path) if is_claimant_endpoint(path) => {
                self.device(tx, limiter, path, body).map(Outcome::Reply)
            }
            _ if !sessions::authenticated(&tx.db, session, tx.now())? => {
                Err(ConsoleError::unauthorized("login_required").into())
            }
            (&Method::POST, "/api/logout") => Self::logout(&tx.db, session).map(Outcome::Reply),
            (&Method::POST, "/api/password") => {
                Self::prepare_password_change(tx, limiter, session, body).map(Outcome::Password)
            }
            (&Method::GET, "/api/session") => Ok(Outcome::Reply(Reply::ok(json!({
                "authenticated": true,
                "capabilities": {
                    "revocation_stops_shares": true,
                    "password_change": true,
                    "contribution": contribution.is_some(),
                }
            })))),
            (&Method::GET, "/api/contribution") if let Some(runtime) = contribution => {
                Ok(Outcome::ViewContribution(runtime))
            }
            (&Method::POST, "/api/contribution") if let Some(runtime) = contribution => {
                match serde_json::from_value::<crate::node::contribution::PolicyChanges>(
                    body.clone(),
                ) {
                    Ok(changes) if changes.validate().is_ok() => {
                        Ok(Outcome::UpdateContribution(runtime, changes))
                    }
                    _ => Ok(Outcome::Reply(Reply::error(
                        StatusCode::BAD_REQUEST,
                        "invalid_request",
                    ))),
                }
            }
            _ => self
                .manage(tx, method, path, query, body)
                .map(Outcome::Reply),
        }
    }

    fn start_dispatch(
        &self,
        method: &Method,
        path_and_query: &str,
        body: &Value,
        client: Client<'_>,
        now: u64,
        node: Option<&crate::node::Runtime>,
    ) -> Result<Dispatch> {
        let (path, query) = path_and_query
            .split_once('?')
            .unwrap_or((path_and_query, ""));
        let mut db = self.lock_db()?;
        let limiter = limits::Limiter {
            source: client.source,
            key: &self.0.source_key,
        };
        let mut tx = database::Management::begin(&mut db, now)?;
        let contribution = node.filter(|runtime| runtime.has_local_contribution());
        let result = self.route_in_tx(
            &mut tx,
            limiter,
            method,
            path,
            query,
            body,
            client.session,
            contribution,
        );
        let outcome = match result {
            Ok(outcome) => outcome,
            Err(error) => {
                let Some(console_error) = error.downcast_ref::<ConsoleError>() else {
                    return Err(error);
                };
                Outcome::Reply(Reply::from_console_error(*console_error))
            }
        };
        // Hold the database guard through publication so runtime order matches durable order.
        if let Some(credential) = tx.commit()? {
            let id = credential.key.id;
            self.0.access.apply_device(credential);
            tracing::debug!(event = "device_credential_published", credential_id = ?id);
        }
        drop(db);
        // Run slow Argon2 work and contribution actions outside `.console.sqlite` so
        // password verification never stalls other console routes or nests locks.
        match outcome {
            Outcome::Reply(reply) => Ok(Dispatch::Done(reply)),
            Outcome::Password(work) => Ok(Dispatch::Password(work)),
            Outcome::ViewContribution(runtime) => {
                Ok(Dispatch::Done(Reply::ok(runtime.contribution_view()?)))
            }
            Outcome::UpdateContribution(runtime, changes) => {
                let policy = runtime.update_contribution(changes, i64::try_from(now / 1_000)?)?;
                Ok(Dispatch::Done(Reply::ok(json!({ "policy": policy }))))
            }
        }
    }

    #[expect(
        clippy::too_many_arguments,
        reason = "async console entry point matching HTTP parts"
    )]
    async fn execute(
        &self,
        method: Method,
        path_and_query: String,
        body: Value,
        session: String,
        source: ClientSource,
        now: u64,
        node: Option<crate::node::Runtime>,
    ) -> Result<Reply> {
        let path = path_and_query
            .split_once('?')
            .map_or(path_and_query.as_str(), |(path, _)| path)
            .to_owned();
        let credential_id = body.get("credential_id").cloned();
        let enrollment_id = body.get("enrollment_id").cloned();
        let console = self.clone();
        let dispatch = tokio::task::spawn_blocking(move || {
            console.start_dispatch(
                &method,
                &path_and_query,
                &body,
                Client {
                    session: &session,
                    source: &source,
                },
                now,
                node.as_ref(),
            )
        })
        .await??;
        let reply = match dispatch {
            Dispatch::Done(reply) => reply,
            Dispatch::Password(work) => match self.0.password_budget.try_admit(work.operation()) {
                Ok(admitted) => {
                    // Wait asynchronously for a compute slot so client disconnect or
                    // HTTP timeout cancels queued requests without occupying blocking threads.
                    let slot = admitted.acquire().await;
                    let console = self.clone();
                    tokio::task::spawn_blocking(move || {
                        console.finish_password_work(work, slot, now)
                    })
                    .await??
                }
                Err(error) => Reply::from_console_error(error),
            },
        };
        tracing::debug!(
            event = "node_console_request",
            path = %path,
            status = reply.status.as_u16(),
            ?credential_id,
            ?enrollment_id
        );
        Ok(reply)
    }

    #[cfg(test)]
    fn dispatch(
        &self,
        method: &Method,
        path_and_query: &str,
        body: &Value,
        client: Client<'_>,
        now: u64,
        node: Option<&crate::node::Runtime>,
    ) -> Result<Reply> {
        let path = path_and_query
            .split_once('?')
            .map_or(path_and_query, |(path, _)| path);
        let reply = match self.start_dispatch(method, path_and_query, body, client, now, node)? {
            Dispatch::Done(reply) => reply,
            Dispatch::Password(work) => {
                let operation = work.operation();
                match self
                    .0
                    .password_budget
                    .try_admit(operation)
                    .and_then(|admitted| admitted.try_acquire_sync(operation))
                {
                    Ok(slot) => self.finish_password_work(work, slot, now)?,
                    Err(error) => Reply::from_console_error(error),
                }
            }
        };
        tracing::debug!(
            event = "node_console_request",
            path,
            status = reply.status.as_u16(),
            credential_id = ?body.get("credential_id"),
            enrollment_id = ?body.get("enrollment_id")
        );
        Ok(reply)
    }
}
