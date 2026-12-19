use super::*;

#[test]
fn a_lost_attachment_does_not_replace_the_healthy_owner_or_renew_its_deadline() {
    let f = Fixture::new();
    let mut host = Memory::new(&f);
    let mut runtime = host.restore(1).unwrap();
    host.registered(&mut runtime, &f);
    let owner = host.stored.as_ref().unwrap().record();
    host.open(&mut runtime, 2);
    host.attachments.insert(connection(2), vec![0]);
    drop(runtime);
    let mut runtime = host.restore(2).unwrap();
    assert!(host.live.contains(&connection(1)));
    assert!(!host.live.contains(&connection(2)));
    assert_eq!(host.stored.as_ref().unwrap().record(), owner);
    host.frame(&mut runtime, &f, 1, "connectionProbeB64");
    assert_eq!(
        host.sent.last().unwrap().1,
        f.frame("connectionProbeAckB64")
    );
}

#[test]
fn uncertain_stop_receipts_cannot_erase_the_persisted_stop_intent() {
    let f = Fixture::new();
    for (write, committed) in [(2, true), (3, false), (3, true)] {
        let mut host = Memory::new(&f);
        host.time = f.time("stop");
        host.seed = Some(f.seed("stop"));
        let mut runtime = host.restore(1).unwrap();
        host.open(&mut runtime, 2);
        host.frame(&mut runtime, &f, 2, "stopInitB64");
        host.time = f.time("");
        host.seed = Some(f.seed(""));
        host.registered(&mut runtime, &f);
        host.fail_write = Some((write, committed));
        assert!(
            control(
                &mut runtime,
                &mut host,
                connection(2),
                &f.frame("stopProofB64"),
                windshare_relay_core::access::RegistrationDecision::Denied
            )
            .is_err()
        );
        assert!(
            !host
                .sent
                .iter()
                .any(|(_, bytes)| bytes == &f.frame("stoppedB64"))
        );
        drop(runtime);
        host.live.clear();
        host.attachments.clear();
        host.fail_write = None;
        let _runtime = host.restore(2).unwrap();
        assert!(matches!(
            host.stored.as_ref().unwrap().record(),
            Record::Stopped(_)
        ));
        assert!(host.stored.as_ref().unwrap().descriptor().is_none());
    }
}

#[test]
fn authority_row_corruption_is_not_interpreted_as_absence() {
    let f = Fixture::new();
    let mut host = Memory::new(&f);
    let mut runtime = host.restore(1).unwrap();
    host.registered(&mut runtime, &f);
    let row = crate::persistence::AuthorityRow::new(host.stored.as_ref().unwrap());
    let mut encoded = serde_json::to_value(row).unwrap();
    encoded["descriptor"] = serde_json::Value::Null;
    let row: crate::persistence::AuthorityRow = serde_json::from_value(encoded).unwrap();
    assert!(
        row.decode(host.identity.relay, host.identity.share)
            .is_err()
    );
}

#[test]
fn vacant_stop_never_writes_authority_or_schedules_an_alarm() {
    let f = Fixture::new();
    let mut host = Memory::new(&f);
    host.time = f.time("stop");
    host.seed = Some(f.seed("stop"));
    let mut runtime = host.restore(1).unwrap();
    host.open(&mut runtime, 2);
    host.frame(&mut runtime, &f, 2, "stopInitB64");
    host.frame(&mut runtime, &f, 2, "stopProofB64");
    assert_eq!(host.writes, 0);
    assert_eq!(
        host.sent.last().unwrap().1,
        windshare_relay_core::error_frame::ErrorFrame::NotFound.encode()
    );
    assert_eq!(runtime.deadline(), None);
    assert!(runtime.can_collect());
    assert!(host.initialized);
}

#[test]
fn stop_expiry_on_wake_or_next_event_keeps_the_object_watermark() {
    let f = Fixture::new();
    for cold in [true, false] {
        let mut host = Memory::new(&f);
        host.time = f.time("stop");
        host.seed = Some(f.seed("stop"));
        let mut runtime = host.restore(1).unwrap();
        host.open(&mut runtime, 2);
        host.frame(&mut runtime, &f, 2, "stopInitB64");
        host.time = f.time("");
        host.seed = Some(f.seed(""));
        host.registered(&mut runtime, &f);
        host.open(&mut runtime, 3);
        host.frame(&mut runtime, &f, 3, "joinB64");
        host.frame(&mut runtime, &f, 2, "stopProofB64");
        let Record::Stopped(receipt) = host.stored.as_ref().unwrap().record() else {
            panic!("receipt")
        };
        let writes = host.writes;
        assert_eq!(host.last_session, 1);
        assert_eq!(runtime.live_deadline(), None);
        assert_eq!(runtime.deadline(), Some(receipt.expires_at()));
        assert!(!runtime.can_collect());
        host.time = receipt.expires_at();
        if cold {
            runtime = host.restore(2).unwrap();
        } else {
            runtime.event(&mut host, Input::Tick).unwrap();
        }
        assert!(host.stored.is_none());
        assert_eq!(host.writes, writes + 1);
        assert_eq!(runtime.deadline(), None);
        assert_eq!(host.last_session, 1);
        assert!(runtime.can_collect());
        assert!(host.initialized);
    }
}
