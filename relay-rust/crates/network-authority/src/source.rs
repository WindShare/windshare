use anyhow::{Result, anyhow};
use windshare_relay_access::source::proxy_source;

/// Source limits belong to the original client only when the TLS ingress is
/// explicitly trusted. Cloudflare overwrites the peer address before this check.
pub fn source_key(peer: Option<&str>, forwarded: Option<&str>, trusted: &str) -> Result<String> {
    let Some(peer) = peer else {
        return Ok("development".into());
    };
    proxy_source(peer, forwarded, trusted)
        .map(|source| source.to_string())
        .map_err(|reason| anyhow!("invalid source: {reason:?}"))
}

#[cfg(test)]
#[path = "source_tests.rs"]
mod tests;
