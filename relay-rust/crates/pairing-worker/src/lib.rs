//! Official pickup ingress. Only this Worker can mint the internal admission.
#![cfg(any(target_arch = "wasm32", test))]
#[cfg(target_arch = "wasm32")]
mod platform;

use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use windshare_pairing_cloudflare::Admission;
use windshare_relay_access::{
    source::SourceBucket,
    ticket::{MAX_TICKET_BYTES, PairingTicket},
    trust::{Generation, TrustStore},
};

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
        if (credential && endpoint == Self::Join)
            || origin.is_some_and(|value| {
                value.is_empty() || !allowed.split(',').any(|item| item.trim() == value)
            })
        {
            return Err(403);
        }
        Ok(endpoint)
    }

    fn admission(
        &self,
        source: SourceBucket,
        authorization: Option<&str>,
        root: &str,
        now: u64,
    ) -> Option<Admission> {
        match (self, authorization) {
            (Self::Join, None) => Some(Admission::Join(source)),
            (Self::Sender, None) => Some(Admission::Anonymous(source)),
            (Self::Join, Some(_)) => None,
            (Self::Sender, Some(value)) => {
                // Only verified claims cross the binding. An invalid presentation
                // must never silently downgrade to an anonymous registration.
                let (ticket, cert) = value.strip_prefix("Bearer ")?.split_once('.')?;
                let root = URL_SAFE_NO_PAD.decode(root).ok()?.try_into().ok()?;
                let generation = Generation::verify(&decode(cert)?, root).ok()?;
                let mut trust = TrustStore::default();
                trust.accept(generation, now).ok()?;
                let ticket = PairingTicket::verify(&decode(ticket)?, &trust, now).ok()?;
                Some(Admission::Account {
                    source,
                    generation,
                    account: ticket.account,
                    expires_at: ticket.expires_at,
                })
            }
        }
    }
}

fn decode(value: &str) -> Option<Vec<u8>> {
    if value.len() > (MAX_TICKET_BYTES * 4).div_ceil(3) {
        return None;
    }
    URL_SAFE_NO_PAD.decode(value).ok()
}

#[cfg(test)]
#[path = "ingress_tests.rs"]
mod tests;
