#![allow(
    clippy::future_not_send,
    reason = "Workers run JS futures on one isolate thread"
)]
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
use crate::{Authority, Environment, Fault, MailDisabled, PepperRing, Signing};
use futures_util::StreamExt;
use std::{
    cell::{Cell, OnceCell},
    rc::Rc,
};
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

fn now_seconds() -> u64 {
    worker::Date::now().as_millis() / 1000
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
#[durable_object]
pub struct NetworkAuthority {
    state: State,
    env: Env,
    mailer: std::result::Result<mail::VerificationMailer, MailDisabled>,
    registration_sends: crate::RegistrationSends,
    signing: OnceCell<Signing>,
    peppers: OnceCell<PepperRing>,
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
        storage::transaction(&self.state, move || {
            let mut authority =
                Authority::with_sends(database, environment, signing, registration_sends)?;
            action(&mut authority, &env)
        })
    }
}
impl DurableObject for NetworkAuthority {
    fn new(state: State, env: Env) -> Self {
        telemetry::install(&env);
        Self {
            state,
            mailer: mail::VerificationMailer::from_env(&env),
            env,
            registration_sends: crate::RegistrationSends::default(),
            signing: OnceCell::new(),
            peppers: OnceCell::new(),
            schema_ready: Cell::new(false),
            publishing: futures_util::lock::Mutex::new(()),
            kv_alarm_deadline: Cell::new(None),
        }
    }
    async fn fetch(&self, mut request: Request) -> Result<Response> {
        let bytes = if request.method() == Method::Get {
            Vec::new()
        } else if let Some(bytes) = read_body(&mut request).await? {
            bytes
        } else {
            return Response::error("request too large", 413);
        };
        if let Some(route) = fleet::Route::parse(&request.path()) {
            return self.fleet(route, &request, &bytes).await;
        }
        let context = routes::Context::new(&request, &self.env)?;
        if let Some(route) = mail::Route::parse(&context.path) {
            return self.email(route, context, &bytes).await;
        }
        match self.transact(move |authority, _| {
            match routes::dispatch(authority, context, &bytes) {
                Ok(response) => Ok(response),
                Err(error) => {
                    if let Some(fault) = error.downcast_ref::<Fault>() {
                        return routes::fault(fault);
                    }
                    Err(error)
                }
            }
        }) {
            Ok(response) => Ok(response),
            Err(error) => {
                tracing::error!(event = "authority_request_failed", %error);
                Response::error("authority temporarily unavailable", 503)
            }
        }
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
