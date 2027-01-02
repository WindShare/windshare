use super::*;
use std::net::Ipv4Addr;

const SENDER: Socket = Socket(1);
const RECEIVER: Socket = Socket(2);
const SOURCE: SourceBucket = SourceBucket::V4(Ipv4Addr::LOCALHOST);
const START: Duration = Duration::from_secs(100);

fn open(id: Socket, admission: &Admission) -> Input {
    Input::Open(id, serde_json::to_string(admission).unwrap())
}

fn sender() -> Runtime {
    let (mut runtime, setup) =
        Runtime::restore(START, Policy::Official, &Inventory::default()).unwrap();
    assert_eq!(setup.deadline, None);
    let opened = runtime
        .apply(START, open(SENDER, &Admission::Anonymous(SOURCE)))
        .unwrap();
    assert_eq!(opened.attachments.len(), 1);
    assert_eq!(opened.limits.len(), 1);
    assert_eq!(opened.deadline, Some(115_000));
    runtime
}

fn command(runtime: &mut Runtime, id: Socket, data: &[u8]) -> Effects {
    runtime
        .apply(START, Input::Message(id, ByteBuf::from(data)))
        .unwrap()
}

#[test]
fn a_late_device_check_cannot_revive_a_route_even_before_the_alarm() {
    let policy = Policy::SelfHosted {
        anonymous: windshare_relay_pairing::Anonymous::Denied,
    };
    let credential = [7; 16];
    let admission = Admission::Device(SOURCE, DeviceGrant::issue(credential, Duration::ZERO));
    let until = device::VALIDITY;
    let before = until.checked_sub(Duration::from_secs(1)).unwrap();
    let (mut live, _) = Runtime::restore(before, policy, &Inventory::default()).unwrap();
    live.apply(before, open(SENDER, &admission)).unwrap();
    let reserved = live
        .apply(
            before,
            Input::Message(SENDER, ByteBuf::from([1, 1, 0, 0, 0, 1, 2])),
        )
        .unwrap();
    let lease = &reserved.frames[0].1[6..];
    let activate = [&[1, 2, 0, 0, 0, 2][..], lease].concat();
    let active = live
        .apply(before, Input::Message(SENDER, ByteBuf::from(activate)))
        .unwrap();
    assert_eq!(active.refresh, Some((SENDER, credential)));
    assert_eq!(active.deadline, Some(millis(until)));
    let mismatch = live
        .apply(
            before,
            Input::Refresh(SENDER, DeviceGrant::issue([9; 16], before)),
        )
        .unwrap();
    assert_eq!(mismatch.attachments.len(), 0);
    assert_eq!(mismatch.deadline, active.deadline);
    live.apply(before, open(RECEIVER, &Admission::Join(SOURCE)))
        .unwrap();
    let join = [&[1, 0x81][..], &lease[..3], &[7; 32]].concat();
    let rejected = live
        .apply(until, Input::Message(RECEIVER, ByteBuf::from(join)))
        .unwrap();
    assert!(rejected.closes.contains(&SENDER));
    assert_eq!(rejected.frames.len(), 1);
    assert_eq!(rejected.frames[0].0, RECEIVER);
    assert_eq!(rejected.frames[0].1[1], 0xc4);
    let late = live
        .apply(
            until,
            Input::Refresh(SENDER, DeviceGrant::issue(credential, before)),
        )
        .unwrap();
    assert_eq!(late.attachments.len(), 0);
    assert!(live.service.device_grant(SENDER).is_none());
    for denied in [Admission::Anonymous(SOURCE), admission] {
        assert_eq!(
            live.apply(until, open(Socket(3), &denied)).unwrap().upgrade,
            Some(Err(403))
        );
    }
}

#[test]
fn committed_reservation_wakes_with_its_original_clock_and_quota() {
    let mut live = sender();
    let refused = command(&mut live, SENDER, &[1, 1, 0, 0, 0, 1, 2]);
    assert_eq!(refused.frames[0].1[1], 0x44);
    assert_eq!(refused.leases.len(), 0);

    let reserved = command(&mut live, SENDER, &[1, 1, 0, 0, 0, 2, 1]);
    let lease = &reserved.frames[0].1[6..];
    let inventory = Inventory {
        generation: None,
        leases: reserved
            .leases
            .into_iter()
            .map(|(key, bytes)| (key, bytes.unwrap()))
            .collect(),
        limits: reserved
            .limits
            .into_iter()
            .map(|(key, _, bytes)| (key, bytes))
            .collect(),
        sockets: reserved
            .attachments
            .into_iter()
            .map(|(id, bytes)| (id, Some(bytes)))
            .collect(),
    };
    let (mut live, restored) = Runtime::restore(START, Policy::Official, &inventory).unwrap();
    assert_eq!(restored.deadline, Some(130_000));
    assert_eq!(restored.report.unwrap().restored_sockets, 1);
    let activated = command(
        &mut live,
        SENDER,
        &[&[1, 2, 0, 0, 0, 3][..], lease].concat(),
    );
    assert_eq!(activated.deadline, Some(145_000));
    live.apply(START, open(RECEIVER, &Admission::Join(SOURCE)))
        .unwrap();
    let join = [&[1, 0x81][..], &lease[..3], &[7; 32]].concat();
    let routed = command(&mut live, RECEIVER, &join);
    assert_eq!(routed.frames[0].0, SENDER);
    assert_eq!(routed.deadline, Some(115_000));
    let expired = live.apply(Duration::from_secs(115), Input::Alarm).unwrap();
    assert_eq!(expired.closes, [RECEIVER]);
    assert_eq!(expired.deadline, Some(145_000));
    let detached = live
        .apply(Duration::from_secs(120), Input::Disconnect(SENDER))
        .unwrap();
    assert_eq!(detached.deadline, Some(145_000));
    let reaped = live.apply(Duration::from_secs(145), Input::Alarm).unwrap();
    assert_eq!(reaped.leases, [(inventory.leases[0].0, None)]);
    assert_eq!(reaped.deadline, None);
}

#[test]
fn refusal_precedes_retirement_and_invalid_input_only_closes_its_owner() {
    let mut live = sender();
    let denied = live
        .apply(START, Input::Open(RECEIVER, "invalid".into()))
        .unwrap();
    assert_eq!(denied.upgrade, Some(Err(403)));
    live.apply(START, open(RECEIVER, &Admission::Join(SOURCE)))
        .unwrap();
    let effects = command(
        &mut live,
        RECEIVER,
        &[&[1, 0x81][..], b"042", &[1; 32]].concat(),
    );
    assert_eq!(effects.frames[0].0, RECEIVER);
    assert_eq!(&effects.frames[0].1[..], &[1, 0xc4, 1]);
    assert_eq!(effects.closes, [RECEIVER]);
    assert_eq!(effects.attachments.len(), 0);
    assert_eq!(effects.leases.len(), 0);
    assert_eq!(command(&mut live, SENDER, &[1]).closes, [SENDER]);
    assert!(live.inputs.is_empty());
}

#[test]
fn a_cold_shard_keeps_the_rollback_barrier_even_after_certificate_expiry() {
    let previous = Generation {
        issuer: [1; 32],
        number: 2,
        key: [2; 32],
        not_before: 1,
        expires_at: START.as_secs(),
    };
    let mut inventory = Inventory {
        generation: Some(ByteBuf::from(previous.encode())),
        ..Inventory::default()
    };
    let (mut runtime, _) = Runtime::restore(START, Policy::Official, &inventory).unwrap();
    let account = |number| Admission::Account {
        source: SOURCE,
        generation: Generation {
            number,
            expires_at: 500,
            ..previous
        },
        account: [1; 16],
        expires_at: 300,
    };
    for (number, status) in [(1, 409), (2, 403)] {
        let refused = runtime
            .apply(START, open(SENDER, &account(number)))
            .unwrap();
        assert_eq!(refused.upgrade, Some(Err(status)));
        assert!(refused.generation.is_none());
    }
    let opened = runtime.apply(START, open(SENDER, &account(3))).unwrap();
    assert_eq!(opened.upgrade, Some(Ok(SENDER)));
    let stored = opened.generation.unwrap();
    assert_eq!(Generation::decode(&stored).unwrap().number, 3);
    let next = runtime.apply(START, open(Socket(3), &account(4))).unwrap();
    assert_eq!(next.closes, [SENDER]);
    let same = runtime.apply(START, open(Socket(4), &account(4))).unwrap();
    assert!(same.generation.is_none());
    assert_eq!(same.closes.len(), 0);
    inventory.generation = Some(ByteBuf::from([0]));
    assert!(matches!(
        Runtime::restore(START, Policy::Official, &inventory),
        Err(RecoveryError::InvalidTrust)
    ));
}

#[test]
fn stale_routed_responses_still_spend_input_budget() {
    let mut live = sender();
    let stale = [&[1, 0x10][..], b"042", &[7; 32 + 16 + 32]].concat();
    for _ in 0..128 {
        assert_eq!(command(&mut live, SENDER, &stale).closes.len(), 0);
    }
    assert_eq!(command(&mut live, SENDER, &stale).closes, [SENDER]);
}
