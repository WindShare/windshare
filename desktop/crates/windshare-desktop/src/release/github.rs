use super::version::ReleaseVersion;
use serde::Deserialize;
use std::time::Duration;

mod proxy;

pub const RELEASES_URL: &str = "https://github.com/WindShare/windshare/releases";
const LATEST_API: &str = "https://api.github.com/repos/WindShare/windshare/releases/latest";
const TIMEOUT: Duration = Duration::from_secs(10);
const MAX_RESPONSE_BYTES: u64 = 1024 * 1024;

#[derive(Debug, PartialEq, Eq)]
pub enum Failure {
    Http(u16),
    Timeout,
    ProxyConfiguration,
    Network,
    InvalidRelease,
}

impl From<ureq::Error> for Failure {
    fn from(error: ureq::Error) -> Self {
        match error {
            ureq::Error::StatusCode(code) => Self::Http(code),
            ureq::Error::Timeout(_) => Self::Timeout,
            _ => Self::Network,
        }
    }
}

pub fn latest() -> Result<ReleaseVersion, Failure> {
    let agent = ureq::Agent::config_builder()
        .proxy(proxy::select(|name| std::env::var_os(name))?)
        .user_agent("WindShare-Desktop")
        .timeout_global(Some(TIMEOUT))
        .max_redirects(0)
        .build()
        .new_agent();
    let mut response = agent
        .get(LATEST_API)
        .header("Accept", "application/vnd.github+json")
        .call()?;
    if response.status() != ureq::http::StatusCode::OK {
        return Err(Failure::Http(response.status().as_u16()));
    }
    let bytes = response
        .body_mut()
        .with_config()
        .limit(MAX_RESPONSE_BYTES)
        .read_to_vec()?;
    parse(&bytes)
}

fn parse(bytes: &[u8]) -> Result<ReleaseVersion, Failure> {
    // Only the version crosses into the UI. Remote URLs and release notes never
    // determine the browser destination or become part of the prompt.
    #[derive(Deserialize)]
    struct Release<'a> {
        tag_name: &'a str,
        draft: bool,
        prerelease: bool,
    }

    let release: Release<'_> =
        serde_json::from_slice(bytes).map_err(|_| Failure::InvalidRelease)?;
    if release.draft || release.prerelease {
        return Err(Failure::InvalidRelease);
    }
    ReleaseVersion::parse(release.tag_name).ok_or(Failure::InvalidRelease)
}

#[cfg(test)]
#[path = "github_tests.rs"]
mod tests;
