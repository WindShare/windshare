use super::{NetworkAuthority, fetch, now_seconds, routes};
use anyhow::{Result, ensure};
use serde_json::{Value, json};
use std::cell::RefCell;
use windshare_relay_access::entitlement::DAY_SECONDS;
use worker::{CacheMode, Method, Request, RequestInit, RequestRedirect, Response};

const GRAPHQL: &str = "https://api.cloudflare.com/client/v4/graphql";
const QUERY: &str = r"query Usage($account: string!, $date: Date!) {
  viewer { accounts(filter: {accountTag: $account}) {
    durableObjectsPeriodicGroups(limit: 1, filter: {date: $date}) { sum { duration rowsRead rowsWritten } }
    durableObjectsInvocationsAdaptiveGroups(limit: 1, filter: {date: $date}) { sum { requests } }
  } }
}";
const CACHE_SECONDS: u64 = 5 * 60;
const MAX_RESPONSE_BYTES: usize = 16 * 1024;

#[derive(Default)]
pub(super) struct Cache(RefCell<Option<(u64, Value)>>);

impl NetworkAuthority {
    pub(super) async fn account_quota(&self, request: &Request) -> worker::Result<Response> {
        let cookie = request.headers().get("Cookie")?.unwrap_or_default();
        let session = routes::admin_session(&cookie).to_owned();
        if let Err(error) = self.transact(move |service, _| service.require_admin(&session)) {
            return error.downcast_ref::<crate::Fault>().map_or_else(
                || Response::error("authority unavailable", 503),
                |fault| routes::fault(fault).map_err(super::failure),
            );
        }
        if !self
            .env
            .var("ANALYTICS_ENABLED")
            .is_ok_and(|value| value.to_string() == "true")
        {
            return Response::from_json(&json!({"status":"unconfigured"}));
        }
        // Verify the session on cache hits too. Never hold a storage transaction
        // open over an external request, even when the analytics service stalls.
        let now = now_seconds();
        if let Some((at, value)) = self.quota.0.borrow().as_ref()
            && now / DAY_SECONDS == at / DAY_SECONDS
            && now.saturating_sub(*at) < CACHE_SECONDS
        {
            return Response::from_json(value);
        }
        let (Ok(account), Ok(token)) = (
            self.env.secret("ANALYTICS_ACCOUNT_ID"),
            self.env.secret("ANALYTICS_READ_TOKEN"),
        ) else {
            return Response::from_json(&json!({"status":"unconfigured"}));
        };
        let data = match query(&account.to_string(), &token.to_string(), now).await {
            Ok(data) => data,
            Err(error) => {
                tracing::warn!(event="account_analytics_unavailable",now,%error);
                return Response::error("analytics unavailable", 503);
            }
        };
        tracing::debug!(event = "account_analytics_read", now);
        self.quota.0.replace(Some((now, data.clone())));
        Response::from_json(&data)
    }
}

async fn query(account: &str, token: &str, now: u64) -> Result<Value> {
    let date = chrono::DateTime::from_timestamp(i64::try_from(now)?, 0)
        .ok_or_else(|| anyhow::anyhow!("invalid date"))?
        .date_naive()
        .to_string();
    let body = json!({"query":QUERY,"variables":{"account":account,"date":date}});
    let mut request = Request::new_with_init(
        GRAPHQL,
        RequestInit::new()
            .with_method(Method::Post)
            .with_redirect(RequestRedirect::Manual)
            .with_cache(CacheMode::NoStore)
            .with_body(Some(body.to_string().into())),
    )
    .map_err(|_| anyhow::anyhow!("invalid analytics request"))?;
    let headers = request
        .headers_mut()
        .map_err(|_| anyhow::anyhow!("invalid headers"))?;
    headers
        .set("Content-Type", "application/json")
        .and_then(|()| headers.set("Authorization", &format!("Bearer {token}")))
        .map_err(|_| anyhow::anyhow!("invalid analytics configuration"))?;
    let bytes = fetch::send_bounded(request, MAX_RESPONSE_BYTES, fetch::REQUEST_TIMEOUT_MS).await?;
    let response: Value = serde_json::from_slice(&bytes)?;
    ensure!(
        response["errors"].is_null() || response["errors"] == json!([]),
        "analytics rejected query"
    );
    let account = &response["data"]["viewer"]["accounts"][0];
    let usage = &account["durableObjectsPeriodicGroups"][0]["sum"];
    let invocations = &account["durableObjectsInvocationsAdaptiveGroups"][0]["sum"]["requests"];
    ensure!(
        [
            invocations,
            &usage["duration"],
            &usage["rowsRead"],
            &usage["rowsWritten"]
        ]
        .iter()
        .all(|n| n.is_number()),
        "missing daily analytics"
    );
    Ok(
        json!({"status":"available","sampled_at":now,"invocations":invocations,"duration":usage["duration"],
        "reads":usage["rowsRead"],"writes":usage["rowsWritten"]}),
    )
}
