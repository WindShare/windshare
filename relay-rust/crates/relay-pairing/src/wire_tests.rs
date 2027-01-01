use super::*;
use alloc::{collections::BTreeMap, vec, vec::Vec};

const LEASE: Lease = Lease {
    slot: Slot(42),
    token: Token([0xab; 32]),
};
const ID: AttemptId = AttemptId([0xcd; 16]);
const ROUTE: Route = Route {
    lease: LEASE,
    attempt: ID,
};
const OP: NonZeroU32 = NonZeroU32::new(0x0102_0304).unwrap();
const POINT: &[u8; 32] = &[0x11; 32];
const TAG: &[u8; 32] = &[0x22; 32];
const PAYLOAD: Delivery = Delivery(&[0x33; 80]);
const REQUEST: Recovery = Recovery(&{
    let mut bytes = [0x22; 36];
    bytes[0] = 0;
    bytes[1] = 0;
    bytes[2] = 0;
    bytes[3] = 7;
    bytes
});

fn sender_commands() -> BTreeMap<&'static str, SenderCommand<'static>> {
    let control = |c| SenderCommand::Control(OP, c);
    let routed = |r| SenderCommand::Routed(ROUTE, r);
    BTreeMap::from([
        ("single", control(Control::Register(Mode::Single))),
        ("reusable", control(Control::Register(Mode::Reusable))),
        ("activate", control(Control::Activate(LEASE))),
        ("renew", control(Control::Renew(LEASE))),
        (
            "resume",
            control(Control::Resume(LEASE, NonZeroU32::new(3).unwrap())),
        ),
        ("release", control(Control::Release(LEASE))),
        ("answer", routed(Response::Answer(POINT))),
        ("deliver", routed(Response::Deliver(PAYLOAD))),
        ("supply", routed(Response::SupplyProof(TAG))),
        ("refuse", routed(Response::Refuse(Refusal::Busy))),
        ("finish", routed(Response::Finish)),
    ])
}

fn join_commands() -> BTreeMap<&'static str, JoinCommand<'static>> {
    BTreeMap::from([
        ("join", JoinCommand::Join(LEASE.slot, POINT)),
        ("rejoin", JoinCommand::Rejoin(LEASE.slot, ID)),
        ("prove", JoinCommand::Prove(TAG)),
        ("recover", JoinCommand::Recover(REQUEST)),
        ("acknowledge", JoinCommand::Acknowledge(TAG)),
    ])
}

fn events() -> BTreeMap<&'static str, Vec<u8>> {
    let reject = |r| Reply::Rejected(r).encode(OP);
    let refuse = |r| JoinEvent::Refused(r).encode();
    BTreeMap::from([
        ("reserved", Reply::Reserved(LEASE).encode(OP)),
        (
            "live",
            Reply::Live {
                ttl_seconds: NonZeroU16::new(45).unwrap(),
            }
            .encode(OP),
        ),
        ("released", Reply::Released.encode(OP)),
        ("lost", reject(Rejection::LeaseLost)),
        ("full", reject(Rejection::Full)),
        ("forbidden", reject(Rejection::Forbidden)),
        ("generation", reject(Rejection::GenerationMismatch)),
        ("throttled", reject(Rejection::Throttled)),
        ("incoming", SenderEvent::Incoming(POINT).encode(ROUTE)),
        ("proof", SenderEvent::Proof(TAG).encode(ROUTE)),
        ("departed", SenderEvent::Departed.encode(ROUTE)),
        ("reconnecting", SenderEvent::Reconnecting.encode(ROUTE)),
        ("request", SenderEvent::Request(REQUEST).encode(ROUTE)),
        ("receipt", SenderEvent::Receipt(TAG).encode(ROUTE)),
        ("answered", JoinEvent::Answered(ID, POINT).encode()),
        ("delivered", JoinEvent::Delivered(PAYLOAD).encode()),
        ("recoveryProof", JoinEvent::RecoveryProof(TAG).encode()),
        ("unavailable", refuse(Refusal::Unavailable)),
        ("busy", refuse(Refusal::Busy)),
        ("rateLimited", refuse(Refusal::RateLimited)),
    ])
}

#[test]
fn cross_runtime_frames() {
    let file: serde_json::Value = serde_json::from_str(include_str!(
        "../../../../core/testvectors/pairing-wire.json"
    ))
    .unwrap();
    let mut sender = sender_commands();
    let mut join = join_commands();
    let mut outputs = events();
    for case in file["cases"].as_array().unwrap() {
        let name = case["name"].as_str().unwrap();
        let bytes = hex::decode(case["hex"].as_str().unwrap()).unwrap();
        let valid = case["valid"].as_bool().unwrap();
        let direction = case["direction"].as_str().unwrap();
        let s = SenderCommand::decode(&bytes);
        let j = JoinCommand::decode(&bytes);
        assert_eq!(s.is_ok(), valid && direction == "fromSender", "{name}");
        assert_eq!(j.is_ok(), valid && direction == "fromJoin", "{name}");
        if !valid {
            continue;
        }
        match direction {
            "fromSender" => assert!(s.ok() == sender.remove(name), "{name}"),
            "fromJoin" => assert!(j.ok() == join.remove(name), "{name}"),
            "toSender" | "toJoin" => assert_eq!(bytes, outputs.remove(name).unwrap(), "{name}"),
            _ => panic!("unknown direction"),
        }
    }
    assert!(sender.is_empty() && join.is_empty() && outputs.is_empty());
}

#[test]
fn bounded_canonical_commands() {
    for n in 0..=MAX_JOIN_COMMAND {
        let bytes = vec![0; n];
        assert!(JoinCommand::decode(&bytes).is_err());
        assert!(SenderCommand::decode(&bytes).is_err());
    }
    let mut bytes = SenderEvent::Departed.encode(ROUTE);
    bytes[1] = 0x11;
    for (size, valid) in [
        (DELIVERY_OVERHEAD, false),
        (DELIVERY_OVERHEAD + 1, true),
        (MAX_DELIVERY, true),
        (MAX_DELIVERY + 1, false),
    ] {
        bytes.resize(HEADER_BYTES + ROUTE_BYTES + size, 0);
        assert_eq!(SenderCommand::decode(&bytes).is_ok(), valid);
    }
    for slot in [0, 42, 999] {
        let lease = Lease {
            slot: Slot::new(slot).unwrap(),
            ..LEASE
        };
        let mut encoded = Reply::Reserved(lease).encode(OP);
        encoded[1] = 0x02;
        assert!(
            SenderCommand::decode(&encoded)
                == Ok(SenderCommand::Control(OP, Control::Activate(lease)))
        );
        encoded.push(1);
        assert!(SenderCommand::decode(&encoded).is_err());
    }
    assert!(Slot::new(1000).is_none());
    assert_eq!(alloc::format!("{:?}", LEASE.token), "[pairing token]");
}
