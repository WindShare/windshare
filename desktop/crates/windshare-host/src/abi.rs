use anyhow::{Context as _, Result, bail};
use native::Api;
use serde::Deserialize;

mod native;

#[cfg(test)]
#[path = "abi_tests.rs"]
mod tests;

const ABI_VERSION: u32 = 1;

#[derive(Clone, Deserialize)]
pub struct Endpoint {
    pub session_id: String,
    pub address: String,
    pub token: String,
    pub log_directory: String,
}

#[derive(Deserialize)]
struct Response {
    abi_version: u32,
    #[serde(default)]
    handle: u64,
    endpoint: Option<Endpoint>,
    #[serde(default)]
    released: bool,
    #[serde(default)]
    error: String,
}

/// Only a validated Stop receipt can authorize another host while this process lives.
#[derive(Clone, Debug, PartialEq, Eq)]
pub enum HostFailure {
    AfterRelease(String),
    ReleaseUnconfirmed(String),
}

impl std::fmt::Display for HostFailure {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self {
            Self::AfterRelease(message) | Self::ReleaseUnconfirmed(message) => f.write_str(message),
        }
    }
}

impl std::error::Error for HostFailure {}

impl From<anyhow::Error> for HostFailure {
    fn from(error: anyhow::Error) -> Self {
        Self::ReleaseUnconfirmed(format!("{error:#}"))
    }
}

fn response(bytes: &[u8]) -> Result<Response> {
    let result = decode(bytes)?;
    if !result.error.is_empty() {
        bail!("{}", result.error);
    }
    Ok(result)
}

fn decode(bytes: &[u8]) -> Result<Response> {
    let result: Response = serde_json::from_slice(bytes)?;
    if result.abi_version != ABI_VERSION {
        bail!("unsupported host ABI version {}", result.abi_version);
    }
    Ok(result)
}

fn stopped(bytes: &[u8]) -> Result<(), HostFailure> {
    let result = decode(bytes)?;
    match (result.released, result.error.is_empty()) {
        (true, true) => Ok(()),
        (true, false) => Err(HostFailure::AfterRelease(result.error)),
        (false, false) => Err(HostFailure::ReleaseUnconfirmed(result.error)),
        (false, true) => Err(HostFailure::ReleaseUnconfirmed(
            "Host did not confirm release".into(),
        )),
    }
}

pub struct Host {
    handle: u64,
    api: &'static Api,
    pub endpoint: Endpoint,
}

impl Host {
    pub fn start() -> Result<Self> {
        let api = Api::get()?;
        let result = response(api.start()?.bytes())?;
        Ok(Self {
            handle: result.handle,
            api,
            endpoint: result.endpoint.context("host endpoint missing")?,
        })
    }

    pub fn close(mut self) -> Result<(), HostFailure> {
        let handle = std::mem::take(&mut self.handle);
        stopped(self.api.stop(handle)?.bytes())
    }
}

impl Drop for Host {
    fn drop(&mut self) {
        if self.handle != 0
            && let Err(error) = self
                .api
                .stop(self.handle)
                .map_err(HostFailure::from)
                .and_then(|buffer| stopped(buffer.bytes()))
        {
            tracing::error!(event = "desktop.host_drop_failed", %error);
        }
    }
}
