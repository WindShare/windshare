use super::{Failure, LATEST_API};
use std::ffi::OsString;
use ureq::{Proxy, http::Uri};

// ureq prefers ALL_PROXY and skips invalid entries. Match the native HTTPS
// policy before handing it the one route allowed for this release check.
pub(super) fn select(getenv: impl Fn(&str) -> Option<OsString>) -> Result<Option<Proxy>, Failure> {
    let setting = |name: &str| {
        getenv(name)
            .filter(|v| !v.is_empty())
            .or_else(|| getenv(&name.to_ascii_lowercase()).filter(|v| !v.is_empty()))
            .map(|v| v.into_string().map_err(|_| Failure::ProxyConfiguration))
            .transpose()
    };
    if setting("NO_PROXY")?.is_some_and(|rules| excluded(&rules)) {
        return Ok(None);
    }
    let raw = match setting("HTTPS_PROXY")? {
        Some(value) => Some(value),
        None => setting("ALL_PROXY")?,
    };
    raw.as_deref().map(parse).transpose()
}

// This client has one HTTPS destination and never follows redirects. IP
// exclusions cannot match it, and resolving it here would bypass proxy DNS.
fn excluded(rules: &str) -> bool {
    let uri = Uri::from_static(LATEST_API);
    let host = uri.host().expect("GitHub API host");
    rules.split(',').any(|entry| {
        let rule = entry.trim().to_ascii_lowercase();
        if rule == "*" {
            return true;
        }
        let domain = rule.strip_suffix(":443").unwrap_or(&rule);
        if let Some(suffix) = domain
            .strip_prefix("*.")
            .or_else(|| domain.strip_prefix('.'))
        {
            return host.strip_suffix(suffix).is_some_and(|s| s.ends_with('.'));
        }
        domain == host || host.strip_suffix(domain).is_some_and(|s| s.ends_with('.'))
    })
}

fn parse(raw: &str) -> Result<Proxy, Failure> {
    let (scheme, authority) = raw.split_once("://").unwrap_or(("http", raw));
    let scheme = match scheme.to_ascii_lowercase().as_str() {
        "http" => "http",
        "https" => "https",
        // WindShare delegates target DNS for both SOCKS spellings.
        "socks5" | "socks5h" => "socks5h",
        _ => return Err(Failure::ProxyConfiguration),
    };
    let authority = authority.strip_suffix('/').unwrap_or(authority);
    if authority.contains(['/', '?', '#']) {
        return Err(Failure::ProxyConfiguration);
    }
    let proxy =
        Proxy::new(&format!("{scheme}://{authority}")).map_err(|_| Failure::ProxyConfiguration)?;
    // An invalid explicit port otherwise silently selects ureq's default.
    let address = authority
        .rsplit_once('@')
        .map_or(authority, |(_, addr)| addr);
    if proxy.host().is_empty()
        || proxy.port() == 0
        || (address != proxy.host() && proxy.uri().port_u16().is_none())
    {
        return Err(Failure::ProxyConfiguration);
    }
    Ok(proxy)
}
