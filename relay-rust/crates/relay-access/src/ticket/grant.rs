use crate::{
    cbor::{Decoder, Encoder, Error},
    entitlement::Entitlement,
};

// Keep the wire shape, audience and signature domain inseparable. Only the
// two grants in this private module can participate in ticket verification.
pub trait Grant: Copy {
    const DOMAIN: &[u8];
    const AUDIENCE: &str;
    const FIELDS: u64;

    fn encode_grant(self, out: &mut Encoder);
    fn decode_grant(input: &mut Decoder<'_>, issued_at: u64) -> Result<Self, Error>;
}

impl Grant for Entitlement {
    const DOMAIN: &[u8] = b"windshare/account-ticket/v1\0";
    const AUDIENCE: &str = "official";
    const FIELDS: u64 = 9;

    fn encode_grant(self, out: &mut Encoder) {
        Self::encode(self, out);
    }

    fn decode_grant(input: &mut Decoder<'_>, issued_at: u64) -> Result<Self, Error> {
        let value = Self::decode(input)?;
        if !value.valid_snapshot(issued_at) {
            return Err(Error::Lifetime);
        }
        Ok(value)
    }
}

/// Account admission to the official pickup service carries no traffic budget.
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub struct Pickup;

impl Grant for Pickup {
    const DOMAIN: &[u8] = b"windshare/pairing-ticket/v1\0";
    const AUDIENCE: &str = "pairing";
    const FIELDS: u64 = 8;

    fn encode_grant(self, _: &mut Encoder) {}

    fn decode_grant(_: &mut Decoder<'_>, _: u64) -> Result<Self, Error> {
        Ok(Self)
    }
}
