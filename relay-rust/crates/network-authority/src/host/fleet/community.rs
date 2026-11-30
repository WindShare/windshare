use super::{
    edge::{FetchError, fetch_public},
    internal_get,
};
use crate::fleet::{
    NodeState,
    community::{
        self, DISCOVERY_PEERS_PATH, MAX_SAMPLE_BYTES, SeedCandidate, SeedFetchOutcome, SeedSample,
        SeedStatus, SeedTarget,
    },
};
use futures_util::future::join_all;
use serde::Deserialize;
use worker::{Env, Request, Response, Result};

const HTTP_OK: u16 = 200;

#[derive(Deserialize)]
struct SeedNodePage {
    entries: Vec<SeedNodeEntry>,
}

#[derive(Deserialize)]
struct SeedNodeEntry {
    spec: SeedNodeSpec,
    state: NodeState,
    report: Option<serde_json::Value>,
    report_stale: bool,
}

#[derive(Deserialize)]
struct SeedNodeSpec {
    alias: String,
    relay: String,
}

const fn classify_fetch_error(error: &FetchError) -> SeedFetchOutcome {
    match error {
        FetchError::Transport(_) | FetchError::HttpStatus(502..=504) => {
            SeedFetchOutcome::Unreachable
        }
        FetchError::Redirect(_) | FetchError::HttpStatus(_) | FetchError::TooLarge => {
            SeedFetchOutcome::InvalidResponse
        }
    }
}

async fn sample_seed(seed: SeedTarget) -> SeedSample {
    let url = format!("{}{DISCOVERY_PEERS_PATH}", seed.relay);
    let outcome = match fetch_public(&url, MAX_SAMPLE_BYTES, "application/json").await {
        Ok(bytes) => SeedFetchOutcome::Ok(bytes),
        Err(error) => {
            tracing::warn!(
                event = "community_seed_sample_failed",
                alias = %seed.alias,
                relay = %seed.relay,
                %error
            );
            classify_fetch_error(&error)
        }
    };
    SeedSample { seed, outcome }
}

pub(super) async fn handle(req: &Request, env: &Env) -> Result<Response> {
    let cookie = req.headers().get("Cookie")?;
    let mut nodes_response = internal_get(env, "/v1/admin/nodes", cookie.as_deref()).await?;
    if nodes_response.status_code() != HTTP_OK {
        return Ok(nodes_response);
    }
    let page: SeedNodePage = nodes_response.json().await?;
    let candidates: Vec<SeedCandidate> = page
        .entries
        .into_iter()
        .map(|entry| SeedCandidate {
            alias: entry.spec.alias,
            relay: entry.spec.relay,
            state: entry.state,
            reporting: entry.report.is_some(),
            report_stale: entry.report_stale,
        })
        .collect();
    let (selected, total_seed_count) = community::select_seeds(&candidates);
    tracing::info!(
        event = "community_observation_started",
        selected = selected.len(),
        total = total_seed_count
    );
    let samples = join_all(selected.into_iter().map(sample_seed)).await;
    let now = worker::Date::now().as_millis() / 1000;
    let snapshot = community::aggregate(samples, total_seed_count, now);
    let seeds_ok = snapshot
        .seeds
        .iter()
        .filter(|seed| seed.status == SeedStatus::Ok)
        .count();
    let seeds_failed = snapshot.seeds.len().saturating_sub(seeds_ok);
    let rejected: usize = snapshot.seeds.iter().map(|seed| seed.rejected_count).sum();
    tracing::info!(
        event = "community_observation_completed",
        seeds_ok,
        seeds_failed,
        peers = snapshot.peers.len(),
        rejected
    );
    Response::from_json(&snapshot)
}
