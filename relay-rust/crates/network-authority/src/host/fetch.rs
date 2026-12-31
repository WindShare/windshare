use futures_util::StreamExt;
use std::fmt;
use worker::{CacheMode, Fetch, Method, Request, RequestInit, RequestRedirect};

pub(super) const REQUEST_TIMEOUT_MS: u32 = 5000;
const HTTP_OK: u16 = 200;
// Match the WHATWG Fetch redirect status set rather than treating 300/304 as redirects.
const REDIRECT_STATUSES: [u16; 5] = [301, 302, 303, 307, 308];

#[derive(Debug)]
pub(super) enum FetchError {
    Transport(String),
    Redirect(u16),
    HttpStatus(u16),
    TooLarge,
}

impl fmt::Display for FetchError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::Transport(detail) => f.write_str(detail),
            Self::Redirect(status) => write!(f, "remote redirect HTTP {status}"),
            Self::HttpStatus(status) => write!(f, "remote HTTP {status}"),
            Self::TooLarge => f.write_str("remote response too large"),
        }
    }
}

impl std::error::Error for FetchError {}

pub(super) async fn fetch_public(
    url: &str,
    limit: usize,
    accept: &str,
    timeout_ms: u32,
) -> std::result::Result<Vec<u8>, FetchError> {
    let mut req = Request::new_with_init(
        url,
        RequestInit::new()
            .with_method(Method::Get)
            .with_redirect(RequestRedirect::Manual)
            .with_cache(CacheMode::NoStore),
    )
    .map_err(|error| FetchError::Transport(error.to_string()))?;
    req.headers_mut()
        .and_then(|headers| headers.set("Accept", accept))
        .map_err(|error| FetchError::Transport(error.to_string()))?;
    send_bounded(req, limit, timeout_ms).await
}

pub(super) async fn send_bounded(
    req: Request,
    limit: usize,
    timeout_ms: u32,
) -> Result<Vec<u8>, FetchError> {
    let signal = web_sys::AbortSignal::timeout_with_u32(timeout_ms);
    let mut response = Fetch::Request(req)
        .send_with_signal(&signal.into())
        .await
        .map_err(|error| FetchError::Transport(error.to_string()))?;
    let status = response.status_code();
    if REDIRECT_STATUSES.contains(&status) {
        return Err(FetchError::Redirect(status));
    }
    if status != HTTP_OK {
        return Err(FetchError::HttpStatus(status));
    }
    let mut stream = response
        .stream()
        .map_err(|error| FetchError::Transport(error.to_string()))?;
    let mut bytes = Vec::new();
    while let Some(chunk) = stream.next().await {
        let chunk = chunk.map_err(|error| FetchError::Transport(error.to_string()))?;
        if bytes.len() + chunk.len() > limit {
            return Err(FetchError::TooLarge);
        }
        bytes.extend_from_slice(&chunk);
    }
    Ok(bytes)
}
