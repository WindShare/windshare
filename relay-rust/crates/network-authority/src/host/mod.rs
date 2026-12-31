#![allow(
    clippy::future_not_send,
    reason = "Workers run JS futures on one isolate thread"
)]
mod api;
mod community;
mod device_login;
mod edge;
mod endpoint;
mod fetch;
mod fleet;
mod history;
mod limits;
mod mail;
mod maintenance;
mod routes;
mod storage;
mod telemetry;
use crate::monitoring::{Activity, Outcome};
use crate::{Authority, Environment, Fault, MailDisabled, PepperRing, Signing, WorkIssuance};
use api::Reply;
use endpoint::Endpoint;
use futures_util::StreamExt;
use std::cell::{Cell, OnceCell, RefCell};
use std::rc::Rc;
use storage::Database;
use worker::{DurableObject, Env, Method, Request, Response, Result, State, durable_object};

const MAX_REQUEST_BYTES: usize = windshare_relay_access::usage::MAX_REPORT_BYTES;
fn failure(error: impl std::fmt::Display) -> worker::Error {
    worker::Error::RustError(error.to_string())
}

async fn read_body(request: &mut Request) -> Result<Option<Vec<u8>>> {
    let mut bytes = Vec::new();
    if let Ok(mut stream) = request.stream() {
        while let Some(chunk) = stream.next().await {
            let chunk = chunk?;
            if bytes.len() + chunk.len() > MAX_REQUEST_BYTES {
                return Ok(None);
            }
            bytes.extend_from_slice(&chunk);
        }
    }
    Ok(Some(bytes))
}

const MILLIS_PER_SECOND: u64 = 1_000;

fn now_seconds() -> u64 {
    worker::Date::now().as_millis() / MILLIS_PER_SECOND
}

struct WorkerEnvironment {
    mail_sender: std::result::Result<Rc<str>, MailDisabled>,
    peppers: PepperRing,
}

impl Environment for WorkerEnvironment {
    fn now(&self) -> u64 {
        now_seconds()
    }
    fn mail_sender(&self) -> std::result::Result<&str, MailDisabled> {
        self.mail_sender.as_deref().map_err(|reason| *reason)
    }
    fn password_peppers(&self) -> &PepperRing {
        &self.peppers
    }

    fn random<const N: usize>(&mut self) -> anyhow::Result<[u8; N]> {
        let mut bytes = [0; N];
        getrandom::fill(&mut bytes).map_err(|error| anyhow::anyhow!("{error}"))?;
        Ok(bytes)
    }
}
struct Instance {
    observations: fleet::Observations,
    work_issuance: RefCell<WorkIssuance>,
    activity: RefCell<Activity>,
    history: RefCell<crate::monitoring::History>,
    observing_idle: Cell<bool>,
}

impl Instance {
    fn add_metrics(&self, snapshot: &mut serde_json::Value, database: &Database) {
        let now = now_seconds();
        snapshot["activity"] = serde_json::json!(self.activity.borrow().report(now));
        snapshot["today"] = match self.history.borrow().today(database, now) {
            Ok(period) => serde_json::json!(period),
            Err(error) => {
                tracing::warn!(event = "monitor_today_unavailable", %error, now);
                serde_json::Value::Null
            }
        };
        snapshot["daily_relay_usage"] = match crate::usage::daily::report(database, now) {
            Ok(days) => serde_json::json!(days),
            Err(error) => {
                tracing::warn!(event = "relay_usage_unavailable", %error, now);
                serde_json::Value::Null
            }
        };
    }
}

#[durable_object]
pub struct NetworkAuthority {
    state: Rc<State>,
    env: Env,
    mailer: std::result::Result<mail::VerificationMailer, MailDisabled>,
    registration_sends: crate::RegistrationSends,
    signing: OnceCell<Signing>,
    peppers: OnceCell<PepperRing>,
    instance: Rc<Instance>,
    schema_ready: Cell<bool>,
    delivery: Rc<fleet::DeliveryQueue>,
}
impl NetworkAuthority {
    pub(super) fn database(&self) -> anyhow::Result<Database> {
        let mut database = Database::new(&self.state);
        if !self.schema_ready.get() {
            // Run table and index DDL once per DO instance outside rollbackable
            // transactions so online requests never run DDL or lose schema setup on abort.
            database.ensure_schema()?;
            // A failed metrics bootstrap must not block login or ticket issuance.
            if let Err(error) = crate::usage::daily::initialize(&mut database, now_seconds()) {
                tracing::warn!(event = "relay_usage_initialization_failed", %error);
            }
            if let Err(error) = crate::monitoring::roster::initialize(&mut database, now_seconds())
            {
                tracing::warn!(event = "monitor_roster_initialization_failed", %error);
            }
            // Bindings are immutable for this instance. Observe a rotation even
            // if the first request under the new sender never asks for email.
            if let Ok(mailer) = &self.mailer {
                let sender = mailer.sender();
                let mut db = database.clone();
                if let Err(error) = storage::transaction(&self.state, move || {
                    crate::governance::public_mail::ActiveSender::observe(&mut db, &sender)
                }) {
                    // Mail operations recheck storage. Login and tickets don't depend on it.
                    tracing::warn!(event = "mail_sender_activation_failed", %error);
                }
            }
            self.schema_ready.set(true);
            tracing::debug!(event = "authority_schema_ready");
        }
        Ok(database)
    }

    pub(super) fn signing(&self) -> anyhow::Result<Signing> {
        if let Some(signing) = self.signing.get() {
            return Ok(signing.clone());
        }
        // Worker vars and secrets are immutable for the lifetime of a Durable Object
        // instance; verify the root-signed online certificate once and reuse it while
        // Authority::new still enforces time-based expiry and rollback barriers.
        let signing = Signing::load(
            &self.env.var("AUTHORITY_ROOT")?.to_string(),
            &self.env.var("AUTHORITY_CERTIFICATE")?.to_string(),
            &self.env.secret("AUTHORITY_SIGNING_SEED")?.to_string(),
        )?;
        let generation = signing.generation.number;
        tracing::debug!(event = "authority_signing_loaded", generation);
        Ok(self.signing.get_or_init(|| signing).clone())
    }

    pub(super) fn peppers(&self) -> anyhow::Result<PepperRing> {
        if let Some(peppers) = self.peppers.get() {
            return Ok(peppers.clone());
        }
        let peppers = PepperRing::parse(&self.env.secret("PASSWORD_PEPPER")?.to_string())?;
        tracing::debug!(
            event = "authority_password_pepper_loaded",
            active = peppers.active_id(),
            count = peppers.len()
        );
        Ok(self.peppers.get_or_init(|| peppers).clone())
    }

    fn transact<T: 'static>(
        &self,
        action: impl FnOnce(&mut Authority<Database, WorkerEnvironment>, &Env) -> anyhow::Result<T>
        + 'static,
    ) -> anyhow::Result<T> {
        let registration_sends = self.registration_sends.clone();
        let signing = self.signing()?;
        let peppers = self.peppers()?;
        let database = self.database()?;
        let env = self.env.clone();
        let environment = WorkerEnvironment {
            mail_sender: self
                .mailer
                .as_ref()
                .map(mail::VerificationMailer::sender)
                .map_err(|reason| *reason),
            peppers,
        };
        self.instance
            .observations
            .transaction(|| {
                storage::transaction(&self.state, move || {
                    let mut authority =
                        Authority::with_sends(database, environment, signing, registration_sends)?;
                    action(&mut authority, &env)
                })
            })
            .inspect_err(|_| {
                // A console read can bootstrap the directory and see that roster
                // before transactionSync confirms the import.
                self.instance.history.borrow().invalidate_roster();
            })
    }

    async fn handle(&self, mut request: Request, endpoint: Endpoint) -> Result<Reply> {
        let bytes = if request.method() == Method::Get {
            Vec::new()
        } else if let Some(bytes) = read_body(&mut request).await? {
            bytes
        } else {
            return Response::error("request too large", 413).map(Reply::Standard);
        };
        match endpoint {
            Endpoint::Mail(route) => {
                let context = routes::Context::new(&request, &self.env, endpoint)?;
                return self
                    .email(route, context, &bytes)
                    .await
                    .map(Reply::Standard);
            }
            Endpoint::Fleet(route) => {
                return self
                    .fleet(route, &request, &bytes)
                    .await
                    .map(Reply::Standard);
            }
            Endpoint::Discovery(_) | Endpoint::Community => {
                return Response::error("not found", 404).map(Reply::Standard);
            }
            Endpoint::Admin(_) | Endpoint::Api(_) => {}
        }
        let context = routes::Context::new(&request, &self.env, endpoint)?;
        let instance = Rc::clone(&self.instance);
        match self.transact(move |authority, _| {
            match routes::dispatch(endpoint, authority, context, &bytes, &instance) {
                Ok(response) => Ok(response),
                Err(error) => {
                    if let Some(fault) = error.downcast_ref::<Fault>() {
                        return routes::fault(fault).map(Reply::Standard);
                    }
                    Err(error)
                }
            }
        }) {
            Ok(response) => Ok(response),
            Err(error) => {
                tracing::error!(event = "authority_request_failed", operation = endpoint.operation(), %error,
                    ray_id = ?request.headers().get("CF-Ray").ok().flatten());
                Response::error("authority temporarily unavailable", 503).map(Reply::Standard)
            }
        }
    }
}
impl DurableObject for NetworkAuthority {
    fn new(state: State, env: Env) -> Self {
        telemetry::install(&env);
        let started = worker::Date::now().as_millis();
        Self {
            state: Rc::new(state),
            mailer: mail::VerificationMailer::from_env(&env),
            env,
            registration_sends: crate::RegistrationSends::default(),
            signing: OnceCell::new(),
            peppers: OnceCell::new(),
            instance: Rc::new(Instance {
                observations: fleet::Observations::default(),
                work_issuance: RefCell::default(),
                activity: RefCell::new(Activity::new(started / MILLIS_PER_SECOND)),
                observing_idle: Cell::new(false),
                history: RefCell::new(crate::monitoring::History::new(
                    std::time::Duration::from_millis(started),
                )),
            }),
            schema_ready: Cell::new(false),
            delivery: Rc::default(),
        }
    }
    async fn fetch(&self, request: Request) -> Result<Response> {
        let Some(endpoint) = Endpoint::parse(&request) else {
            return Response::error("not found", 404);
        };
        let result = self.handle(request, endpoint).await;
        // Only observe committed results. A successful transaction callback
        // can still roll back, and email delivery may suspend between requests.
        if let Some(service) = endpoint.service() {
            let outcome = match &result {
                Ok(Reply::AccountCreated(_)) => Outcome::AccountCreated,
                Ok(Reply::RelayStatus(_, receipt)) => Outcome::RelayStatus(*receipt),
                Ok(Reply::Standard(response)) => Outcome::Response(service, response.status_code()),
                Err(_) => Outcome::HandlerError(service),
            };
            let now = now_seconds();
            self.instance.activity.borrow_mut().record(now, outcome);
            self.record_history(now, outcome);
        }
        result.map(|reply| match reply {
            Reply::Standard(response)
            | Reply::AccountCreated(response)
            | Reply::RelayStatus(response, _) => response,
        })
    }

    async fn alarm(&self) -> Result<Response> {
        self.reconcile_alarm().await.map_err(failure)?;
        // Return Ok once reconciliation and any required re-arm succeed so the
        // Workers runtime does not layer its own retries on top of RETRY_BACKOFF_MS;
        // unexpected reconciliation or re-arm failures propagate above so the
        // runtime retries the alarm instead of stranding pending KV updates.
        Response::empty()
    }
}
