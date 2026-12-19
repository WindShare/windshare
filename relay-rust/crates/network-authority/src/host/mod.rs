#![allow(
    clippy::future_not_send,
    reason = "Workers run JS futures on one isolate thread"
)]
mod activity;
mod api;
mod community;
mod device_login;
mod edge;
mod fetch;
mod fleet;
mod mail;
mod maintenance;
mod routes;
mod storage;
mod telemetry;
use crate::{Authority, Environment, Fault, PepperRing, Signing, WorkIssuance};
use activity::{Activity, Outcome};
use api::{Reply, Route};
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
#[derive(Clone)]
struct WorkerEnvironment {
    email_delivery_configured: bool,
    peppers: PepperRing,
}

impl Environment for WorkerEnvironment {
    fn now(&self) -> u64 {
        now_seconds()
    }
    fn email_delivery_configured(&self) -> bool {
        self.email_delivery_configured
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
fn now_seconds() -> u64 {
    worker::Date::now().as_millis() / 1000
}

struct Instance {
    work_issuance: RefCell<WorkIssuance>,
    activity: RefCell<Activity>,
}

impl Instance {
    fn report(&self) -> serde_json::Value {
        serde_json::json!(self.activity.borrow().report(now_seconds()))
    }
}

#[durable_object]
pub struct NetworkAuthority {
    state: State,
    env: Env,
    signing: OnceCell<Signing>,
    peppers: OnceCell<PepperRing>,
    instance: Rc<Instance>,
    schema_ready: Cell<bool>,
    publishing: futures_util::lock::Mutex<()>,
    kv_alarm_deadline: Cell<Option<u64>>,
}
impl NetworkAuthority {
    pub(super) fn database(&self) -> anyhow::Result<Database> {
        let database = Database::new(&self.state);
        if !self.schema_ready.get() {
            // Run table and index DDL once per DO instance outside rollbackable
            // transactions so online requests never run DDL or lose schema setup on abort.
            database.ensure_schema()?;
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

    fn environment(&self, email_delivery_configured: bool) -> anyhow::Result<WorkerEnvironment> {
        Ok(WorkerEnvironment {
            email_delivery_configured,
            peppers: self.peppers()?,
        })
    }

    fn transact<T: 'static>(
        &self,
        email_delivery_configured: bool,
        action: impl FnOnce(&mut Authority<Database, WorkerEnvironment>, &Env) -> anyhow::Result<T>
        + 'static,
    ) -> anyhow::Result<T> {
        let signing = self.signing()?;
        let environment = self.environment(email_delivery_configured)?;
        let database = self.database()?;
        let env = self.env.clone();
        storage::transaction(&self.state, move || {
            let mut authority = Authority::new(database, environment, signing)?;
            action(&mut authority, &env)
        })
    }

    async fn handle(&self, mut request: Request, route: Route) -> Result<Reply> {
        let bytes = if request.method() == Method::Get {
            Vec::new()
        } else if let Some(bytes) = read_body(&mut request).await? {
            bytes
        } else {
            return Response::error("request too large", 413).map(Reply::Standard);
        };
        let action = match route {
            Route::RegistrationEmail => {
                return self
                    .email(&request, &bytes, None)
                    .await
                    .map(Reply::Standard);
            }
            Route::ProfileEmail => {
                let bearer = routes::bearer(&request)?;
                return self
                    .email(&request, &bytes, Some(bearer))
                    .await
                    .map(Reply::Standard);
            }
            Route::Fleet(route) => {
                return self
                    .fleet(route, &request, &bytes)
                    .await
                    .map(Reply::Standard);
            }
            Route::PostRequired => {
                return Response::error("POST required", 405).map(Reply::Standard);
            }
            Route::NotFound => return Response::error("not found", 404).map(Reply::Standard),
            Route::Transaction(action) => action,
        };
        let context = routes::Context::new(&request, &self.env)?;
        let instance = Rc::clone(&self.instance);
        let email_delivery_configured = mail::Webhook::configured(&self.env).is_some();
        match self.transact(
            email_delivery_configured,
            move |authority, _| match routes::dispatch(
                authority, context, &bytes, action, &instance,
            ) {
                Ok(response) => Ok(response),
                Err(error) => {
                    if let Some(fault) = error.downcast_ref::<Fault>() {
                        return routes::fault(fault).map(Reply::Standard);
                    }
                    Err(error)
                }
            },
        ) {
            Ok(response) => Ok(response),
            Err(error) => {
                tracing::error!(event = "authority_request_failed", ?action, %error,
                    ray_id = ?request.headers().get("CF-Ray").ok().flatten());
                Response::error("authority temporarily unavailable", 503).map(Reply::Standard)
            }
        }
    }
}
impl DurableObject for NetworkAuthority {
    fn new(state: State, env: Env) -> Self {
        telemetry::install(&env);
        Self {
            state,
            env,
            signing: OnceCell::new(),
            peppers: OnceCell::new(),
            instance: Rc::new(Instance {
                work_issuance: RefCell::default(),
                activity: RefCell::new(Activity::new(now_seconds())),
            }),
            schema_ready: Cell::new(false),
            publishing: futures_util::lock::Mutex::new(()),
            kv_alarm_deadline: Cell::new(None),
        }
    }
    async fn fetch(&self, request: Request) -> Result<Response> {
        let route = Route::parse(&request.method(), &request.path());
        let result = self.handle(request, route).await;
        // Only observe committed results. A successful transaction callback
        // can still roll back, and email delivery may suspend between requests.
        if let Some(service) = route.service() {
            let outcome = match &result {
                Ok(Reply::AccountCreated(_)) => Outcome::AccountCreated,
                Ok(Reply::Standard(response)) => Outcome::Response(response.status_code()),
                Err(_) => Outcome::HandlerError,
            };
            self.instance
                .activity
                .borrow_mut()
                .record(now_seconds(), service, outcome);
        }
        result.map(|reply| match reply {
            Reply::Standard(response) | Reply::AccountCreated(response) => response,
        })
    }

    async fn alarm(&self) -> Result<Response> {
        // Clear the cached deadline before awaiting the publishing lock so any
        // concurrent request re-arms from authoritative alarm storage.
        self.kv_alarm_deadline.set(None);
        self.reconcile_alarm().await.map_err(failure)?;
        // Return Ok once reconciliation and any required re-arm succeed so the
        // Workers runtime does not layer its own retries on top of RETRY_BACKOFF_MS;
        // unexpected reconciliation or re-arm failures propagate above so the
        // runtime retries the alarm instead of stranding pending KV updates.
        Response::empty()
    }
}
