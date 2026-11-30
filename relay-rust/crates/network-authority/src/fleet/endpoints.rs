use crate::Fault;
use anyhow::{Result, ensure};
use percent_encoding::percent_decode_str;
use url::{Host, Url};

fn valid_domain(domain: &str) -> bool {
    let name = domain.strip_suffix('.').unwrap_or(domain);
    name.len() <= 253
        && name.split('.').all(|label| {
            !label.is_empty()
                && label.len() <= 63
                && !label.starts_with('-')
                && !label.ends_with('-')
                && (label.as_bytes().get(2..4) != Some(b"--") || label.starts_with("xn--"))
                && label
                    .bytes()
                    .all(|c| c.is_ascii_alphanumeric() || c == b'-')
        })
}

fn base(raw: &str) -> Result<Url> {
    let authority = raw.strip_prefix("https://").ok_or(Fault::Invalid)?;
    let (authority, path) = authority.split_once('/').unwrap_or((authority, ""));
    ensure!(
        !authority.is_empty()
            && !authority.contains('@')
            && !raw.contains(['?', '#', '\\'])
            && !raw.bytes().any(|byte| byte.is_ascii_control())
            && raw.trim_matches(|c: char| c.is_whitespace() || c == '\u{feff}') == raw,
        Fault::Invalid
    );
    // URL parsers erase dot segments before exposing the path. The signed spelling must pass first.
    for segment in path.split('/') {
        for (index, _) in segment.match_indices('%') {
            ensure!(
                segment
                    .as_bytes()
                    .get(index + 1..index + 3)
                    .is_some_and(|s| s.iter().all(u8::is_ascii_hexdigit)),
                Fault::Invalid
            );
        }
        let decoded = percent_decode_str(segment)
            .decode_utf8()
            .map_err(|_| Fault::Invalid)?;
        ensure!(!matches!(decoded.as_ref(), "." | ".."), Fault::Invalid);
    }
    let mut url = Url::parse(raw).map_err(|_| Fault::Invalid)?;
    ensure!(url.port() != Some(0), Fault::Invalid);
    match url.host().ok_or(Fault::Invalid)? {
        Host::Domain(domain) => ensure!(valid_domain(domain), Fault::Invalid),
        Host::Ipv4(ip) => ensure!(
            authority.split(':').next() == Some(ip.to_string().as_str()),
            Fault::Invalid
        ),
        Host::Ipv6(ip) => {
            if let Some(v4) = ip.to_ipv4_mapped() {
                url.set_ip_host(v4.into()).map_err(|()| Fault::Invalid)?;
            }
        }
    }
    Ok(url)
}

const RESERVED_DNS_SUFFIXES: [&str; 6] =
    ["localhost", "local", "internal", "invalid", "onion", "arpa"];

fn is_public_domain(domain: &str) -> bool {
    domain.contains('.')
        && !domain.ends_with('.')
        && !RESERVED_DNS_SUFFIXES.contains(&domain.rsplit('.').next().unwrap_or(""))
}

/// # Errors
/// Rejects non-origin inputs and hosts outside public DNS enrollment.
pub fn public_origin(raw: &str) -> Result<String> {
    let url = base(raw)?;
    let Some(Host::Domain(domain)) = url.host() else {
        return Err(Fault::Invalid.into());
    };
    ensure!(
        url.path() == "/" && is_public_domain(domain),
        Fault::Invalid
    );
    Ok(url.origin().ascii_serialization())
}

/// Validates a community gossip `relay_endpoint` (`wss://<host>[:<port>][<path>]/v2/ws`),
/// permitting public DNS domains as well as public IPv4/IPv6 literals for domainless nodes.
///
/// # Errors
/// Rejects non-WSS endpoints, non-canonical paths/hosts, reserved domains, and non-public IPs.
pub fn community_relay_base(relay_endpoint: &str) -> Result<(String, String, bool)> {
    let without_scheme = relay_endpoint
        .strip_prefix("wss://")
        .ok_or(Fault::Invalid)?;
    let without_ws = without_scheme
        .strip_suffix("/v2/ws")
        .ok_or(Fault::Invalid)?;
    ensure!(
        !without_ws.is_empty() && !without_ws.ends_with('/'),
        Fault::Invalid
    );
    let candidate = format!("https://{without_ws}");
    let url = base(&candidate)?;
    let ip_literal = match url.host().ok_or(Fault::Invalid)? {
        Host::Domain(domain) => {
            ensure!(is_public_domain(domain), Fault::Invalid);
            false
        }
        Host::Ipv4(ip) => {
            ensure!(super::dns::is_public(ip.into()), Fault::Invalid);
            true
        }
        Host::Ipv6(ip) => {
            ensure!(super::dns::is_public(ip.into()), Fault::Invalid);
            true
        }
    };
    let canonical_base = url.as_str().trim_end_matches('/').to_owned();
    let expected_endpoint = format!(
        "wss://{}/v2/ws",
        canonical_base
            .strip_prefix("https://")
            .ok_or(Fault::Invalid)?
    );
    ensure!(expected_endpoint == relay_endpoint, Fault::Invalid);
    let host = url.host_str().ok_or(Fault::Invalid)?.to_owned();
    Ok((canonical_base, host, ip_literal))
}

pub(super) fn relay_identity(raw: &str) -> Result<String> {
    let url = base(raw)?;
    let address = &url[url::Position::BeforeHost..];
    Ok(format!(
        "wss://{}/v2/ws",
        address.strip_suffix('/').unwrap_or(address)
    ))
}

/// # Errors
/// STUN entries must already be spelled as their canonical host and nonzero UDP port.
pub fn stun_host(raw: &str) -> Result<String> {
    let (host, port) = raw
        .strip_prefix("stun:")
        .and_then(|v| v.rsplit_once(':'))
        .ok_or(Fault::Invalid)?;
    let port = port.parse::<u16>().map_err(|_| Fault::Invalid)?;
    let url = base(&format!("https://{host}"))?;
    ensure!(
        port > 0 && Some(host) == url.host_str() && format!("stun:{host}:{port}") == raw,
        Fault::Invalid
    );
    Ok(host.to_owned())
}
