use super::transport;
use anyhow::{Context, Result, anyhow};
use url::Url;
use windshare_relay_access::descriptor::decode_public_key;
pub(super) use windshare_relay_access::descriptor::{
    Authority, Envelope, MAX_DESCRIPTOR_BYTES as MAX_RECORD, PublicRelay, Purpose, Services,
    json_array_bound, offers_community_service,
};

pub struct Record {
    pub(super) envelope: Envelope,
    pub(super) key: String,
    pub(super) endpoint: String,
    pub(super) origin: Url,
    pub(super) expires: u64,
    pub(super) issued: u64,
    pub(super) services: Services,
    pub(super) authority: Option<Authority>,
    pub(super) public_relay: PublicRelay,
}

impl Record {
    pub(super) const fn offers_community_service(&self) -> bool {
        offers_community_service(
            self.authority.is_some(),
            self.services.relay,
            self.services.stun,
            self.public_relay,
        )
    }

    pub fn verify(envelope: Envelope, purpose: Purpose, now: u64) -> Result<Self> {
        let verified = envelope
            .verify(purpose, now)
            .map_err(|error| anyhow!("{error}"))?;
        if let Some(authority) = &verified.authority {
            decode_public_key(&authority.issuer).context("authority issuer")?;
        }
        let endpoint = crate::Endpoint::parse(&verified.relay_endpoint)?;
        let origin = transport::relay_origin(endpoint.relay_url())?;
        Ok(Self {
            envelope,
            key: verified.node_key,
            endpoint: verified.relay_endpoint,
            origin,
            expires: verified.expires_at,
            issued: verified.issued_at,
            services: verified.services,
            authority: verified.authority,
            public_relay: verified.public_relay,
        })
    }
}

#[cfg(test)]
#[path = "record_tests.rs"]
pub(super) mod tests;
