use super::*;
use windshare_relay_core::access::{Attribution, RegistrationDecision, RegistrationRequest};
use windshare_relay_core::error_frame::{ErrorFrame, RetryAfter};

#[test]
fn registration_waiting_on_access_keeps_its_original_deadline_under_pressure() {
    let f = Fixture::new();
    let mut host = Memory::new(&f);
    let mut runtime = host.restore(1).unwrap();
    host.open(&mut runtime, 1);
    let deadline = runtime.live_deadline().unwrap();
    let request =
        RegistrationRequest::from_frame(connection(1), &f.frame("registerInitB64")).unwrap();
    host.time.0 += 1;
    assert!(runtime.begin_registration(&mut host, &request).unwrap());
    assert_eq!(runtime.live_deadline(), Some(deadline));

    let limit = u64::try_from(config::limits().handshakes.concurrent).unwrap();
    for id in 2..=limit {
        host.open(&mut runtime, id);
    }
    host.time = UnixMillis(deadline.0 - 1);
    host.open(&mut runtime, limit + 1);
    assert_eq!(host.live.len(), usize::try_from(limit).unwrap());
    assert!(host.live.contains(&connection(1)));
    assert!(host.live.contains(&connection(limit + 1)));
    assert_eq!(runtime.live_deadline(), Some(deadline));

    let decision = RegistrationDecision::Granted(Attribution::Anonymous);
    let granted = request.resolve(decision, host.time);
    runtime.event(&mut host, Input::Register(granted)).unwrap();
    assert!(host.seed.is_none());
    assert!(host.live.contains(&connection(1)));
}

#[test]
fn credential_follows_reservation_and_recovered_grace_until_lapse() {
    let f = Fixture::new();
    let mut host = Memory::new(&f);
    let mut runtime = host.restore(1).unwrap();
    let credential = [7; 16];
    let grant = RegistrationDecision::Granted(Attribution::Credential {
        principal: [6; 16],
        credential,
    });
    host.open(&mut runtime, 1);
    control(
        &mut runtime,
        &mut host,
        connection(1),
        &f.frame("registerInitB64"),
        grant,
    )
    .unwrap();
    assert!(host.stored.is_none());
    assert_eq!(runtime.registration_credential(host.time), Some(credential));
    for key in ["registerProofB64", "descriptorUploadB64"] {
        host.frame(&mut runtime, &f, 1, key);
    }
    assert_eq!(runtime.registration_credential(host.time), Some(credential));
    host.close(connection(1)).unwrap();
    runtime
        .event(&mut host, Input::Disconnected(connection(1)))
        .unwrap();
    let mut restored = host.restore(2).unwrap();
    assert_eq!(
        restored.registration_credential(host.time),
        Some(credential)
    );
    host.time = restored.deadline().unwrap();
    assert_eq!(restored.registration_credential(host.time), None);
    restored.event(&mut host, Input::Tick).unwrap();
    assert_eq!(restored.registration_credential(host.time), None);
    assert!(host.stored.is_none());
}

#[test]
fn access_failure_is_retryable_without_claiming_sender_ownership() {
    let f = Fixture::new();
    let mut host = Memory::new(&f);
    let mut runtime = host.restore(1).unwrap();
    host.open(&mut runtime, 1);
    control(
        &mut runtime,
        &mut host,
        connection(1),
        &f.frame("registerInitB64"),
        RegistrationDecision::SERVICE_UNAVAILABLE,
    )
    .unwrap();
    assert!(host.stored.is_none());
    assert!(host.sent.iter().any(|(_, bytes)| bytes
        == &ErrorFrame::AccessUnavailable(RetryAfter::from_millis(1_000).unwrap()).encode()));
}
