use super::{failure, fleet::Route};
use serde::Serialize;
use serde_json::json;
use worker::{Env, Method, Request, RequestInit, Response, ScheduleContext, ScheduledEvent, event};

const AUTHORITY_OBJECT: &str = "network-authority-v1";
pub(super) const PRUNE_PATH: &str = "/internal/revocations/prune";

#[event(scheduled)]
pub async fn scheduled(_event: ScheduledEvent, env: Env, context: ScheduleContext) {
    super::telemetry::install(&env);
    // Independent requests keep directory/KV failures out of the log transaction.
    for path in [Route::Tick.path(), PRUNE_PATH] {
        let env = env.clone();
        context.wait_until(async move {
            match internal(&env, path, (None, None), &json!({})).await {
                Ok(response) if response.status_code() == 200 => {}
                Ok(response) => tracing::error!(
                    event = "authority_maintenance_failed",
                    path,
                    status = response.status_code()
                ),
                Err(error) => tracing::error!(event="authority_maintenance_failed",path,%error),
            }
        });
    }
}

pub(super) async fn internal(
    env: &Env,
    path: &str,
    auth: (Option<&str>, Option<&str>),
    body: &impl Serialize,
) -> worker::Result<Response> {
    let payload = serde_json::to_vec(body).map_err(failure)?;
    let url = format!("https://internal{path}");
    let body = js_sys::Uint8Array::from(payload.as_slice());
    let mut request = Request::new_with_init(
        &url,
        RequestInit::new()
            .with_method(Method::Post)
            .with_body(Some(body.into())),
    )?;
    let headers = request.headers_mut()?;
    headers.set("Content-Type", "application/json")?;
    headers.set("X-Authority-Source", "internal")?;
    if let Some(cookie) = auth.0 {
        headers.set("Cookie", cookie)?;
    }
    if let Some(csrf) = auth.1 {
        headers.set("X-CSRF-Token", csrf)?;
    }
    env.durable_object("AUTHORITY")?
        .id_from_name(AUTHORITY_OBJECT)?
        .get_stub()?
        .fetch_with_request(request)
        .await
}
