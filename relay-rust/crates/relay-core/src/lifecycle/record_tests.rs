extern crate std;

use core::{num::NonZeroU64, ops::Range};
use std::{string::String, vec::Vec};

use serde::Deserialize;

use super::*;
use crate::{
    registration::RegisterInit,
    stop::StopInit,
    test_vectors::{bytes, relay_identity, session_case},
};

// Control frames open with an eight-byte header before their body.
const FRAME_HEADER_BYTES: usize = 8;
// Share ID, instance and key hash open the WS2X body.
const STOP_ROUTE_BYTES: usize = 12 + 16 + 16;
// Distinct bytes, so the layout test pins their order.
const GRACE_DEADLINE: u64 = 0x0102_0304_0506_0708;
const STOP_EXPIRES_AT: u64 = 0x2122_2324_2526_2728;
const OWNER_EPOCH: u64 = 0x1112_1314_1516_1718;

#[derive(Deserialize)]
struct Vector {
    #[serde(rename = "relayIdentityB64")]
    relay_identity: String,
    #[serde(rename = "registerInitB64")]
    register_init: String,
    #[serde(rename = "stopInitB64")]
    stop_init: String,
}

struct Fixture {
    relay: RelayIdentity,
    register_init: Vec<u8>,
    stop_init: Vec<u8>,
}

impl Fixture {
    fn new() -> Self {
        let vector: Vector = session_case("relay-capacity-registration");
        Self {
            relay: relay_identity(&vector.relay_identity),
            register_init: bytes(&vector.register_init),
            stop_init: bytes(&vector.stop_init),
        }
    }

    fn registration(&self) -> Registration {
        *RegisterInit::decode(&self.register_init)
            .unwrap()
            .registration()
    }

    fn operation(&self) -> OperationId {
        OperationId {
            relay: self.relay,
            share: self.registration().route().share_id(),
            incarnation: Incarnation::new([7; 16]).unwrap(),
            connection: ConnectionRef {
                id: NonZeroU64::new(0x0102).unwrap(),
                generation: NonZeroU64::new(3).unwrap(),
            },
            sequence: NonZeroU64::MAX,
        }
    }

    fn route(&self) -> PublishedRoute {
        PublishedRoute {
            attribution: crate::access::Attribution::Anonymous,
            relay: self.relay,
            registration: self.registration(),
        }
    }

    fn ownership(&self) -> OwnershipId {
        self.route().ownership(
            OwnershipEpoch::new(NonZeroU64::new(OWNER_EPOCH).unwrap()),
            self.operation().connection,
        )
    }

    fn published(&self) -> Record {
        Record::Published(OwnedRoute {
            route: self.route(),
            epoch: self.ownership().epoch,
            owner: self.ownership().connection,
        })
    }

    fn grace(&self) -> Record {
        Record::Grace(GraceRoute::new(
            self.route(),
            self.ownership(),
            UnixMillis(GRACE_DEADLINE),
        ))
    }

    fn stopped(&self) -> Record {
        let stop = StopInit::decode(&self.stop_init).unwrap();
        Record::Stopped(StoppedShare {
            relay: stop.relay(),
            fact: crate::lifecycle::stopping::StopFact {
                route: stop.route(),
                share_instance: stop.share_instance(),
                stop_id: stop.stop_id(),
            },
            expires_at: UnixMillis(STOP_EXPIRES_AT),
        })
    }

    fn pending(&self, cleanup: StopCleanup) -> PendingStop {
        let Record::Stopped(stopped) = self.stopped() else {
            unreachable!()
        };
        PendingStop::new(self.operation(), stopped.fact, cleanup)
    }

    /// Format, kind and relay, then the shared frame's body from its share ID.
    fn prefix(&self, kind: u8, frame: &[u8], body_bytes: usize) -> Vec<u8> {
        let body = &frame[FRAME_HEADER_BYTES..FRAME_HEADER_BYTES + body_bytes];
        [&[FORMAT, kind][..], self.relay.as_bytes(), body].concat()
    }
}

#[test]
fn records_persist_registration_ownership_and_stop_facts_in_the_shared_frame_order() {
    let fixture = Fixture::new();
    // Capacity belongs to the socket, not the durable registration record.
    let registration_body = fixture.register_init.len()
        - FRAME_HEADER_BYTES
        - crate::flow::ReceiveCapacity::ENCODED_BYTES;
    let connection = [&0x0102_u64.to_be_bytes()[..], &3_u64.to_be_bytes()].concat();
    let ownership = [&OWNER_EPOCH.to_be_bytes()[..], &connection].concat();
    let stop = StopInit::decode(&fixture.stop_init).unwrap();
    let cases = [
        (
            fixture.published(),
            [
                fixture.prefix(PUBLISHED, &fixture.register_init, registration_body),
                crate::access::Attribution::Anonymous.encode().to_vec(),
                ownership.clone(),
            ]
            .concat(),
        ),
        (
            fixture.grace(),
            [
                fixture.prefix(GRACE, &fixture.register_init, registration_body),
                crate::access::Attribution::Anonymous.encode().to_vec(),
                GRACE_DEADLINE.to_be_bytes().to_vec(),
                ownership,
            ]
            .concat(),
        ),
        (
            fixture.stopped(),
            [
                fixture.prefix(STOPPED, &fixture.stop_init, STOP_ROUTE_BYTES),
                stop.stop_id().as_bytes().to_vec(),
                STOP_EXPIRES_AT.to_be_bytes().to_vec(),
            ]
            .concat(),
        ),
    ];
    for (record, expected) in cases {
        assert_eq!(record.relay(), fixture.relay);
        assert_eq!(record.share(), fixture.registration().route().share_id());
        let encoded = record.encode();
        assert_eq!(encoded.as_bytes(), expected, "{record:?}");
        assert_eq!(Record::decode(&expected), Ok(record));
    }
    assert_eq!(
        fixture
            .pending(StopCleanup::Reservation(fixture.operation()))
            .record()
            .encode()
            .as_bytes()
            .len(),
        STOPPING_BYTES
    );
}

#[test]
fn stopping_records_preserve_the_exact_cleanup_obligation_in_bounded_bytes() {
    let fixture = Fixture::new();
    let mut old = fixture.operation();
    old.incarnation = Incarnation::new([8; 16]).unwrap();
    old.connection.generation = NonZeroU64::new(4).unwrap();
    old.sequence = NonZeroU64::MIN;
    for (cleanup, tag, width) in [
        (StopCleanup::None, CLEANUP_NONE, 0),
        (
            StopCleanup::Reservation(old),
            CLEANUP_RESERVATION,
            OPERATION_BYTES,
        ),
        (
            StopCleanup::Owner(old.connection()),
            CLEANUP_OWNER,
            CONNECTION_BYTES,
        ),
    ] {
        let pending = fixture.pending(cleanup);
        let record = pending.record();
        let encoded = record.encode();
        let raw = encoded.as_bytes();
        let tag_offset = HEADER_BYTES + STOP_FACT_BYTES + OPERATION_BYTES + 1;
        assert_eq!(raw.len(), tag_offset + 1 + width);
        assert!(raw.len() <= MAX_RECORD_BYTES);
        assert_eq!(raw[tag_offset], tag);
        assert_eq!(raw[0], FORMAT);
        assert_eq!(raw[1], STOPPING);
        let stopped = fixture.stopped().encode();
        assert_eq!(
            &raw[2..HEADER_BYTES + STOP_FACT_BYTES],
            &stopped.as_bytes()[2..HEADER_BYTES + STOP_FACT_BYTES]
        );
        assert_eq!(Record::decode(raw), Ok(record));
        assert_eq!(record.relay(), fixture.relay);
        assert_eq!(record.share(), fixture.registration().route().share_id());

        // Partial storage writes and trailing garbage never erase a fence.
        for length in 0..raw.len() {
            assert!(Record::decode(&raw[..length]).is_err());
        }
        assert_eq!(
            Record::decode(&[raw, &[0]].concat()),
            Err(RecordError::Length)
        );
    }
}

#[test]
fn stopping_records_reject_unknown_cleanup_and_zero_operation_or_connection_fields() {
    let fixture = Fixture::new();
    let operation = fixture.operation();
    let cleanup_start = HEADER_BYTES + STOP_FACT_BYTES + OPERATION_BYTES + 1;
    let pending_start = HEADER_BYTES + STOP_FACT_BYTES;
    for cleanup in [
        StopCleanup::Reservation(operation),
        StopCleanup::Owner(operation.connection()),
    ] {
        let stored = fixture.pending(cleanup).record().encode();
        let raw = stored.as_bytes();
        let mut unknown = raw.to_vec();
        unknown[cleanup_start] = CLEANUP_OWNER + 1;
        assert_eq!(Record::decode(&unknown), Err(RecordError::Field));
        let zeroed = |start: usize, width: usize| {
            let mut invalid = raw.to_vec();
            invalid[start..start + width].fill(0);
            assert_eq!(Record::decode(&invalid), Err(RecordError::Field));
        };
        for start in [pending_start, cleanup_start + 1] {
            if start == cleanup_start + 1 && matches!(cleanup, StopCleanup::Owner(_)) {
                zeroed(start, 8);
                zeroed(start + 8, 8);
            } else {
                zeroed(start, 16);
                zeroed(start + 16, 8);
                zeroed(start + 24, 8);
                zeroed(start + 32, 8);
            }
        }
    }
}

#[test]
fn stored_bytes_that_this_kernel_did_not_write_are_refused() {
    let fixture = Fixture::new();
    let published = fixture.published().encode().as_bytes().to_vec();
    let grace = fixture.grace().encode().as_bytes().to_vec();
    let stopped = fixture.stopped().encode().as_bytes().to_vec();
    let edit = |bytes: &[u8], range: Range<usize>, value: u8| {
        let mut edited = bytes.to_vec();
        edited[range].fill(value);
        edited
    };
    let ownership = HEADER_BYTES + REGISTRATION_BYTES;
    let cases = [
        (Vec::new(), RecordError::Length),
        (
            published[..published.len() - 1].to_vec(),
            RecordError::Length,
        ),
        ([&published[..], &[0]].concat(), RecordError::Length),
        (grace[..grace.len() - 1].to_vec(), RecordError::Length),
        (
            stopped[..stopped.len() - size_of::<u64>()].to_vec(),
            RecordError::Length,
        ),
        (edit(&stopped, 0..1, FORMAT + 1), RecordError::Format),
        (edit(&grace, 0..1, FORMAT - 1), RecordError::Format),
        (edit(&published, 1..2, 0), RecordError::Kind),
        (edit(&published, 1..2, STOPPING + 1), RecordError::Kind),
        // Relay identity, then a share ID no longer derived from its key hash.
        (edit(&published, 2..34, 0), RecordError::Field),
        (edit(&published, 34..35, 0xff), RecordError::Field),
        (edit(&stopped, 34..35, 0xff), RecordError::Field),
        // Instance remains authenticated by the registration.
        (edit(&published, 46..62, 0), RecordError::Field),
        // The owner's epoch, connection slot and generation, also after a
        // grace deadline, and the stop ID.
        (
            edit(&published, ownership..ownership + 8, 0),
            RecordError::Field,
        ),
        (
            edit(&published, ownership + 8..ownership + 16, 0),
            RecordError::Field,
        ),
        (
            edit(&published, ownership + 16..ownership + 24, 0),
            RecordError::Field,
        ),
        (
            edit(&grace, ownership + 8..ownership + 16, 0),
            RecordError::Field,
        ),
        (
            edit(&grace, ownership + 16..ownership + 24, 0),
            RecordError::Field,
        ),
        (
            edit(&grace, ownership + 24..ownership + 32, 0),
            RecordError::Field,
        ),
        (edit(&stopped, 78..94, 0), RecordError::Field),
    ];
    for (bytes, error) in cases {
        assert_eq!(Record::decode(&bytes), Err(error), "{bytes:02x?}");
    }
}
