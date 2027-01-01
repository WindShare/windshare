use super::{JoinEvent, Lease, NonZeroU32, Reply, Route, SenderEvent, VERSION};
use alloc::vec::Vec;

impl Lease {
    fn append(self, bytes: &mut Vec<u8>) {
        let n = self.slot.index();
        bytes.extend(
            [n / 100, n / 10 % 10, n % 10]
                .map(|digit| b'0' + u8::try_from(digit).expect("decimal digit")),
        );
        bytes.extend(self.token.0);
    }
}

impl Reply {
    pub fn encode(self, request: NonZeroU32) -> Vec<u8> {
        let kind = match self {
            Self::Reserved(_) => 0x41,
            Self::Live { .. } => 0x42,
            Self::Released => 0x43,
            Self::Rejected(_) => 0x44,
        };
        let mut bytes = Vec::from([VERSION, kind]);
        bytes.extend(request.get().to_be_bytes());
        match self {
            Self::Reserved(lease) => lease.append(&mut bytes),
            Self::Live { ttl_seconds } => bytes.extend(ttl_seconds.get().to_be_bytes()),
            Self::Released => {}
            Self::Rejected(reason) => bytes.push(reason as u8),
        }
        bytes
    }
}

impl SenderEvent<'_> {
    pub fn encode(self, route: Route) -> Vec<u8> {
        let (kind, body): (u8, &[u8]) = match self {
            Self::Incoming(point) => (0x50, point),
            Self::Proof(proof) => (0x51, proof),
            Self::Departed => (0x52, &[]),
            Self::Reconnecting => (0x53, &[]),
            Self::Request(request) => (0x54, request.0),
            Self::Receipt(receipt) => (0x55, receipt),
        };
        let mut bytes = Vec::from([VERSION, kind]);
        route.lease.append(&mut bytes);
        bytes.extend(route.attempt.0);
        bytes.extend_from_slice(body);
        bytes
    }
}

impl JoinEvent<'_> {
    pub fn encode(self) -> Vec<u8> {
        match self {
            Self::Answered(attempt, point) => {
                let mut bytes = Vec::from([VERSION, 0xc1]);
                bytes.extend(attempt.0);
                bytes.extend(point);
                bytes
            }
            Self::Delivered(payload) => [&[VERSION, 0xc2], payload.0].concat(),
            Self::RecoveryProof(proof) => [&[VERSION, 0xc3][..], proof].concat(),
            Self::Refused(reason) => Vec::from([VERSION, 0xc4, reason as u8]),
        }
    }
}
