//! Official pickup ingress. Only this Worker can mint the internal admission.
#![cfg(any(target_arch = "wasm32", test))]
#[cfg(target_arch = "wasm32")]
mod platform;

use windshare_pairing_cloudflare::{Admission, Grant};
use windshare_relay_access::source::SourceBucket;

#[derive(Debug, PartialEq, Eq)]
enum Endpoint {
    Sender,
    Join,
}

impl Endpoint {
    fn resolve(
        path: &str,
        origin: Option<&str>,
        allowed: &str,
        credential: bool,
    ) -> Result<Self, u16> {
        let endpoint = match path {
            "/v1/pairing/sender" => Self::Sender,
            "/v1/pairing/join" => Self::Join,
            _ => return Err(404),
        };
        // A device or relay credential must never silently degrade to anonymous access.
        if credential
            || origin.is_some_and(|value| {
                value.is_empty() || !allowed.split(',').any(|item| item.trim() == value)
            })
        {
            return Err(403);
        }
        Ok(endpoint)
    }

    fn admission(&self, source: SourceBucket) -> Admission {
        match self {
            Self::Sender => Admission::Sender(source, Grant::Anonymous),
            Self::Join => Admission::Join(source),
        }
    }
}

#[cfg(test)]
#[path = "ingress_tests.rs"]
mod tests;
