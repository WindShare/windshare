mod delivery;
mod edge;
mod observation;
mod public_directory;
mod public_dns;
mod reconcile;
mod route;
use super::maintenance::internal;
use super::{
    NetworkAuthority, WorkerEnvironment, failure,
    routes::{self, Context},
    storage::Database,
};
use crate::{
    Authority, Environment, Fault,
    fleet::{
        publication::{Publication, Publisher, Release, Revision},
        topology::Spec,
    },
};
use anyhow::Result;
pub(super) use delivery::DeliveryQueue;
pub(super) use edge::handle_edge;
pub(super) use observation::Observations;
pub(super) use public_directory::serve as public_directory;
use reconcile::ReconcileMode;
use route::PostCommitReconcile;
pub(super) use route::Route;
use serde_json::{Value, json};
use worker::{Env, Method, Request, Response};

const EXPIRY_ALERT_SECONDS: u64 = 14 * 86400;

// Keep TEST_DIRECTORY_RELEASE overrides out of release Worker deployments so
// production binaries stay pinned to the compiled offline root keys.
#[cfg(all(feature = "test-release", not(debug_assertions)))]
compile_error!("`test-release` feature must not be enabled in release Worker builds");

fn release(#[allow(unused_variables)] env: &Env) -> Result<Release> {
    #[cfg(feature = "test-release")]
    if let Ok(value) = env.var("TEST_DIRECTORY_RELEASE") {
        return Ok(serde_json::from_str(&value.to_string())?);
    }
    Release::bundled()
}

fn directory(store: &mut Database, env: &Env) -> Result<Publication> {
    if let Some(head) = Publication::load(store)? {
        return Ok(head);
    }
    let head = import_directory(store, env)?;
    crate::monitoring::roster::reconcile(store, super::now_seconds())?;
    Ok(head)
}
fn import_directory(
    store: &mut Database,
    #[allow(unused_variables)] env: &Env,
) -> Result<Publication> {
    #[cfg(feature = "test-release")]
    if let Ok(value) = env.var("TEST_DIRECTORY_RELEASE") {
        return Publication::bootstrap(store, &serde_json::from_str(&value.to_string())?, &[]);
    }
    Publication::import_bundled(store)
}
fn signer(env: &Env) -> Result<Publisher> {
    Publisher::new(
        &release(env)?,
        serde_json::from_str(&env.var("DIRECTORY_CERTIFICATE")?.to_string())?,
        &env.secret("DIRECTORY_SIGNING_SEED")?.to_string(),
    )
}
type Service = Authority<Database, WorkerEnvironment>;
fn console_revision(authority: &mut Service, env: &Env) -> Result<(Revision, reconcile::Delivery)> {
    let revision = directory(&mut authority.store, env)?.revision()?;
    let delivery = reconcile::console_delivery(&authority.store, &revision.digest);
    Ok((revision, delivery))
}

pub(super) fn node_snapshot(
    authority: &mut Service,
    env: &Env,
    node: &crate::NodeDetails,
) -> Result<Value> {
    let directory = node_directory(authority, env, &node.node.spec.node_key)?;
    Ok(json!({ "node": node, "directory": directory }))
}

fn node_directory(authority: &mut Service, env: &Env, key: &str) -> Result<Value> {
    // A detail refresh only needs this node's membership, even in a large fleet.
    let (revision, delivery) = console_revision(authority, env)?;
    Ok(json!({
        "generation": revision.generation,
        "serial": revision.serial,
        "digest": revision.digest,
        "listed": revision.keys.iter().any(|listed| listed == key),
        "kv_delivery": delivery,
    }))
}

pub(super) fn console(authority: &mut Service, env: &Env) -> Result<Value> {
    let (revision, delivery) = console_revision(authority, env)?;
    let now = authority.environment.now();
    let mut value = serde_json::to_value(&revision)?;
    value["kv_delivery"] = json!(delivery);
    value["validity"] = json!(revision.validity(i64::try_from(now)?));
    let ticket_expiry = authority.signing.generation.expires_at;
    let alert_time = now + EXPIRY_ALERT_SECONDS;
    value["expiring_certificates"] = json!({
        "ticket": (ticket_expiry <= alert_time).then_some(ticket_expiry),
        "directory": (revision.certificate_expires <= i64::try_from(alert_time)?).then_some(revision.certificate_expires)
    });
    if let Ok(origin) = env.var("API_ORIGIN") {
        value["setup"] = json!({"url":origin.to_string(),"issuer":env.var("AUTHORITY_ROOT")?.to_string(),"certificate":authority.signing.certificate});
    }
    Ok(value)
}
impl NetworkAuthority {
    pub(super) async fn fleet(
        &self,
        route: Route,
        req: &Request,
        bytes: &[u8],
    ) -> worker::Result<Response> {
        if req.method() != Method::Post {
            return Response::error("not found", 404);
        }
        let ctx = Context::new(req, &self.env, super::Endpoint::Fleet(route))?;
        let bytes = bytes.to_vec();
        // A rejected fleet command rolls back the whole transaction, including
        // bootstrap and projection writes. Network reads and KV writes run outside it.
        let instance = self.instance.clone();
        let result = self.transact(move |service, env| {
            let mut receipt = dispatch(service, env, route, &ctx, &bytes)?;
            if matches!(route, Route::Enroll | Route::Manage) {
                crate::monitoring::roster::reconcile(
                    &mut service.store,
                    service.environment.now(),
                )?;
                instance
                    .observations
                    .stamp(&mut service.store, &mut receipt)?;
            }
            Ok(receipt)
        });
        // A failed renewal transaction cannot strand the last committed head in SQLite.
        match route.reconcile_policy() {
            PostCommitReconcile::AlwaysAudit => {
                let _ = self.reconcile_and_schedule(ReconcileMode::AuditKv).await;
            }
            PostCommitReconcile::OnCommitPending if result.is_ok() => {
                // The receipt describes the committed projection. A slow mirror must
                // neither delay its response nor turn a successful write into a timeout.
                let delivery = self.reconcile_and_schedule(ReconcileMode::PendingOnly);
                self.state.wait_until(async move {
                    let _ = delivery.await;
                });
            }
            PostCommitReconcile::OnCommitPending | PostCommitReconcile::None => {}
        }
        match result {
            Ok(value) => {
                if matches!(route, Route::Enroll | Route::Manage) {
                    self.instance.history.borrow().invalidate_roster();
                }
                Response::from_json(&value)
            }
            Err(error) => error.downcast_ref::<Fault>().map_or_else(
                || {
                    tracing::error!(event="fleet_command_failed",%error);
                    Response::error("fleet temporarily unavailable", 503)
                },
                |fault| routes::fault(fault).map_err(failure),
            ),
        }
    }

    pub(super) async fn reconcile_alarm(&self) -> Result<()> {
        self.delivery.alarm_fired();
        match self
            .reconcile_and_schedule(ReconcileMode::PendingOnly)
            .await
        {
            Ok(outcome) => {
                tracing::info!(event = "directory_kv_alarm_handled", ?outcome);
                Ok(())
            }
            Err(error) => {
                tracing::warn!(event = "directory_kv_alarm_failed", %error);
                Err(error)
            }
        }
    }
}

fn dispatch(
    service: &mut Service,
    env: &Env,
    route: Route,
    ctx: &Context,
    bytes: &[u8],
) -> Result<Value> {
    if route != Route::Tick {
        routes::verify_admin_csrf(&ctx.session, &ctx.csrf)?;
        service.require_admin(&ctx.session)?;
    }
    match route {
        Route::Prepare => {}
        Route::Enroll => {
            directory(&mut service.store, env)?;
            let spec: Spec = routes::parse(bytes)?;
            let node = service.enroll(&ctx.session, spec, &signer(env)?)?;
            let details = service.node_details(node)?;
            return node_snapshot(service, env, &details);
        }
        Route::Manage => {
            directory(&mut service.store, env)?;
            let command = routes::parse(bytes)?;
            if let Some(node) = service.manage(&ctx.session, &command, &signer(env)?)? {
                let details = service.node_details(node)?;
                return node_snapshot(service, env, &details);
            }
            let directory = node_directory(service, env, &command.node_key)?;
            return Ok(json!({ "removed": command.node_key, "directory": directory }));
        }
        Route::Tick => {
            let mut head = directory(&mut service.store, env)?;
            return tick(service, env, &mut head);
        }
    }
    Ok(json!({}))
}

fn tick(service: &mut Service, env: &Env, head: &mut Publication) -> Result<Value> {
    let now = service.environment.now();
    let expiry = head.revision()?.certificate_expires;
    if expiry <= i64::try_from(now + EXPIRY_ALERT_SECONDS)?
        || service.signing.generation.expires_at <= now + EXPIRY_ALERT_SECONDS
    {
        tracing::warn!(
            event = "network_certificate_expiring",
            directory_expires = expiry,
            ticket_expires = service.signing.generation.expires_at
        );
    }
    match signer(env) {
        Ok(publisher) => {
            if head.renew(&publisher, now)? {
                head.save(&mut service.store)?;
            }
        }
        Err(error) => tracing::error!(event="directory_renewal_failed", %error),
    }
    Ok(json!({}))
}
