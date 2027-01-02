use super::*;
use crate::{
    Connection, Failure, ReceiveConnectivity, ReceiveDownloadInput, ReceiveOpenInput,
    ReceiveOpenRequest, ReceiveSelection, supershare::tests::test_controller,
};
use std::sync::Arc;

fn seed_receive_session(
    controller: &crate::Controller,
    pending: &mut BTreeMap<u64, Request>,
    receives: &serde_json::Value,
) {
    let payload = serde_json::json!({
        "version": 1,
        "snapshot": {
            "session_id": "session-1",
            "revision": 1,
            "shares": [],
            "receive_session": {
                "session_id": "rs:1",
                "state": "connected",
                "share_id": "share-1",
                "share_instance": "inst-a",
                "synthetic_root": "root",
                "current_directory": "root",
                "root_loaded": true
            },
            "receives": receives
        }
    });
    receive(&controller.shared, pending, &payload.to_string()).unwrap();
}

#[test]
fn conflict_pages_reply_only_to_the_requesting_drawer() {
    use std::task::{Context, Poll, Waker};

    let (controller, receiver) = test_controller();
    let mut pending = BTreeMap::new();
    let original = controller.model();
    let mut cx = Context::from_waker(Waker::noop());
    let request = crate::ConflictPageRequest {
        revision: u64::MAX,
        offset: 8,
    };
    let mut read = std::pin::pin!(controller.receive_conflict_page("task", request));
    let mut stale = std::pin::pin!(controller.receive_conflict_page("old", request));
    assert!(read.as_mut().poll(&mut cx).is_pending());
    assert!(stale.as_mut().poll(&mut cx).is_pending());
    for id in 1..=2 {
        let req = Request {
            id: id.to_string(),
            command: receiver.try_recv().unwrap(),
        };
        let wire = serde_json::to_value(&req).unwrap();
        assert_eq!(wire["command"], "receive_conflict_page");
        assert_eq!(wire["conflict_page"]["revision"], request.revision);
        assert_eq!(wire["conflict_page"]["offset"], request.offset);
        pending.insert(id, req);
    }
    receive(&controller.shared, &mut pending,
        r#"{"version":1,"id":"2","error":{"code":"receive_conflicts_changed","message":"expired"}}"#).unwrap();
    assert_eq!(stale.as_mut().poll(&mut cx), Poll::Ready(None));
    assert!(read.as_mut().poll(&mut cx).is_pending());
    receive(&controller.shared, &mut pending,
        r#"{"version":1,"id":"1","conflict_page":[{"path":"ninth","kind":"revision-conflict","restart_id":"one"}]}"#).unwrap();
    let Poll::Ready(Some(items)) = read.as_mut().poll(&mut cx) else {
        panic!("page not received")
    };
    assert_eq!(items[0].restart_id.as_deref(), Some("one"));
    assert!(pending.is_empty());
    assert!(Arc::ptr_eq(&original, &controller.model()));
}

fn single_path_download(path: &str) -> ReceiveDownloadInput {
    ReceiveDownloadInput {
        origin: crate::DownloadOrigin::Direct,
        session_id: "rs:1".into(),
        destination: "/tmp/downloads".into(),
        selection: ReceiveSelection::Paths(vec![path.into()]),
        display_name: Some(path.into()),
        display_kind: None,
        connectivity: None,
    }
}

#[test]
fn completed_snapshot_before_download_reply_reports_each_attempt_once() {
    use crate::{DownloadNotice, ReceiveChange, ReceiveTransitions};
    use serde_json::json;

    for (state, expected) in [
        ("completed", DownloadNotice::Completed("folder")),
        ("partial", DownloadNotice::Partial),
        ("failed", DownloadNotice::Failed),
    ] {
        let (controller, receiver) = test_controller();
        let mut pending = BTreeMap::new();
        seed_receive_session(&controller, &mut pending, &json!([]));
        let op = controller
            .receive_download(single_path_download("a.bin"))
            .unwrap();
        pending.insert(
            1,
            Request {
                id: "1".into(),
                command: receiver.try_recv().unwrap(),
            },
        );
        let queued = controller.model();
        let snapshot = json!({"session_id":"session-1","revision":2,"shares":[],"receives":[{
            "operation_id":op, "state":state, "attempt":1, "started_attempt":1,
            "destination_root":"folder", "name":"a.bin"
        }]});
        receive(
            &controller.shared,
            &mut pending,
            &json!({"version":1, "snapshot":snapshot}).to_string(),
        )
        .unwrap();
        let reconnected = controller.model();
        let reply = json!({"version":1, "id":"1", "download_transfer_id":op, "snapshot":snapshot})
            .to_string();
        receive(&controller.shared, &mut pending, &reply).unwrap();
        let confirmed = controller.model();
        assert_eq!(reconnected.revision, confirmed.revision);
        receive(&controller.shared, &mut pending, &reply).unwrap();
        let replayed = controller.model();

        for frames in [
            vec![&queued, &confirmed, &replayed],
            vec![&queued, &reconnected, &reconnected, &confirmed, &replayed],
        ] {
            let mut transitions = ReceiveTransitions::default();
            let mut count = 0;
            for pair in frames.windows(2) {
                transitions.observe(pair[0], pair[1], |row, change| {
                    assert_eq!(row.operation_id, op);
                    assert_eq!(change, ReceiveChange::Download(expected));
                    assert!(pair[1].pending_receive_starts.is_empty());
                    count += 1;
                });
            }
            assert_eq!(count, 1, "{state}");
        }
    }
}

#[test]
fn rejected_download_binds_the_blocker_without_claiming_a_launch_or_rebinding_on_replay() {
    let (controller, receiver) = test_controller();
    let mut pending = BTreeMap::new();
    seed_receive_session(
        &controller,
        &mut pending,
        &serde_json::json!([{
            "operation_id":"transfer", "name":"a.bin", "destination_root":"downloads",
            "attempt":3, "started_attempt":2, "state":"preparing", "receive_operation_id":"checkpoint"
        }]),
    );
    let before = controller.model();
    let op = controller
        .receive_download(single_path_download("a.bin"))
        .unwrap();
    pending.insert(
        1,
        Request {
            id: "1".into(),
            command: receiver.try_recv().unwrap(),
        },
    );
    let rejection = serde_json::json!({
        "version":1, "id":"1",
        "error":{"code":"receive_requires_attention","message":"needs restart"},
        "receive_blocker":{"transfer_id":"transfer","started_attempt":1,"revision":1,"receive_operation_id":"original"}
    }).to_string();
    for _ in 0..2 {
        receive(&controller.shared, &mut pending, &rejection).unwrap();
    }
    let after = controller.model();
    assert!(after.pending_receive_starts.is_empty());
    let events = &after.action_events;
    assert_eq!(events.since(&before.action_events).count(), 1);
    assert_eq!(
        events
            .accepted_downloads_since(&before.action_events)
            .count(),
        0
    );
    let event = events.latest().unwrap();
    assert!(
        matches!(&event.action, crate::HostAction::Download { operation_id, .. } if *operation_id == op)
    );
    let rejected = event.result.as_ref().unwrap_err();
    let blocker = rejected.blocker.as_ref().unwrap();
    assert_eq!(blocker.transfer_id, "transfer");
    assert_eq!(blocker.started_attempt, 1);
    assert_eq!(blocker.receive_operation_id, "original");

    drop(receiver);
    assert!(!controller.receive_resume(
        crate::TransferLaunch::from_receive("transfer", "rs:2"),
        None
    ));
    let local = controller.model();
    assert_eq!(
        local
            .action_events
            .latest()
            .unwrap()
            .action
            .download_session(),
        Some("rs:2")
    );
    let rejection = local
        .action_events
        .latest()
        .unwrap()
        .result
        .as_ref()
        .unwrap_err();
    let blocker = rejection.blocker.as_ref().unwrap();
    assert_eq!(blocker.started_attempt, 2);
    assert_eq!(blocker.receive_operation_id, "checkpoint");
    assert_eq!(blocker.revision, before.revision);
}

#[test]
fn rejected_receive_commands_clear_launch_fences_without_snapshot_revision_advance() {
    let (controller, receiver) = test_controller();
    let mut pending = BTreeMap::new();
    seed_receive_session(
        &controller,
        &mut pending,
        &serde_json::json!([
            {
                "operation_id": "dl-drift",
                "session_id": "rs:1",
                "share_instance": "inst-a",
                "continuation": "source_changed",
                "name": "drifted.bin",
                "kind": "file",
                "target_path": "drifted.bin",
                "destination": "/tmp/downloads/drifted.bin",
                "destination_root": "/tmp/downloads",
                "state": "partial",
                "has_source_drift": true
            },
            {
                "operation_id": "dl-paused",
                "session_id": "rs:1",
                "share_instance": "inst-a",
                "continuation": "ready",
                "name": "paused.bin",
                "kind": "file",
                "target_path": "paused.bin",
                "destination": "/tmp/downloads/paused.bin",
                "destination_root": "/tmp/downloads",
                "state": "paused",
                "can_resume": true,
                "can_redownload": true
            }
        ]),
    );

    // Triggering the same rejected single-entry download twice (identical error code/message)
    // must clear its fence immediately each time even though model.revision never advances.
    for req_id in [1_u64, 2_u64] {
        assert!(
            controller
                .receive_download(single_path_download("drifted.bin"))
                .is_some()
        );
        pending.insert(
            req_id,
            Request {
                id: req_id.to_string(),
                command: receiver.try_recv().unwrap(),
            },
        );
        assert!(
            controller
                .model()
                .has_pending_receive_start("inst-a", "drifted.bin")
        );

        let rejection = serde_json::json!({
            "version": 1,
            "id": req_id.to_string(),
            "error": {
                "code": "receive_needs_new_link",
                "message": "changed items cannot be finished from this link"
            }
        });
        receive(&controller.shared, &mut pending, &rejection.to_string()).unwrap();
        let model = controller.model();
        assert_eq!(model.revision, 1);
        assert!(!model.has_pending_receive_start("inst-a", "drifted.bin"));
        assert!(model.pending_receive_starts.is_empty());
        assert_eq!(
            model
                .action_events
                .latest()
                .unwrap()
                .result
                .as_ref()
                .err()
                .map(|e| e.failure.code.as_str()),
            Some("receive_needs_new_link")
        );
    }

    // Rejected resume and redownload commands also clear their entry fences immediately.
    assert!(controller.receive_resume(
        crate::TransferLaunch::from_receive("dl-paused", "rs:2"),
        None
    ));
    pending.insert(
        3,
        Request {
            id: "3".into(),
            command: receiver.try_recv().unwrap(),
        },
    );
    assert!(
        controller
            .model()
            .has_pending_receive_start("inst-a", "paused.bin")
    );
    receive(
        &controller.shared,
        &mut pending,
        r#"{"version":1,"id":"3","error":{"code":"share_stopped","message":"share ended"}}"#,
    )
    .unwrap();
    assert!(
        !controller
            .model()
            .has_pending_receive_start("inst-a", "paused.bin")
    );
    assert_eq!(
        controller
            .model()
            .action_events
            .latest()
            .unwrap()
            .result
            .as_ref()
            .err()
            .map(|e| e.failure.code.as_str()),
        Some("share_stopped")
    );

    let resumed = controller.model();
    assert_eq!(
        resumed
            .action_events
            .latest()
            .unwrap()
            .action
            .download_session(),
        Some("rs:2")
    );
    assert!(controller.receive_redownload(
        crate::TransferLaunch::from_transfers("dl-paused"),
        crate::DiscardIntent::if_no_progress(String::new()),
        None
    ));
    pending.insert(
        4,
        Request {
            id: "4".into(),
            command: receiver.try_recv().unwrap(),
        },
    );
    assert!(
        controller
            .model()
            .has_pending_receive_start("inst-a", "paused.bin")
    );
    receive(
        &controller.shared,
        &mut pending,
        r#"{"version":1,"id":"4","error":{"code":"receive_needs_new_link","message":"needs new link"}}"#,
    )
    .unwrap();
    assert!(
        !controller
            .model()
            .has_pending_receive_start("inst-a", "paused.bin")
    );
    let rejected = controller.model();
    assert!(rejected.pending_receive_starts.is_empty());
    assert_eq!(
        rejected.action_events.latest().unwrap().action,
        crate::HostAction::Redownload(crate::TransferLaunch::from_transfers("dl-paused"))
    );
}

#[test]
fn concurrent_receive_fences_survive_unrelated_snapshots_and_release_per_reply() {
    let (controller, receiver) = test_controller();
    let mut pending = BTreeMap::new();
    seed_receive_session(&controller, &mut pending, &serde_json::json!([]));

    let op_a = controller
        .receive_download(single_path_download("a.bin"))
        .unwrap();
    pending.insert(
        1,
        Request {
            id: "1".into(),
            command: receiver.try_recv().unwrap(),
        },
    );
    let _op_b = controller
        .receive_download(single_path_download("b.bin"))
        .unwrap();
    pending.insert(
        2,
        Request {
            id: "2".into(),
            command: receiver.try_recv().unwrap(),
        },
    );
    assert!(
        controller
            .model()
            .has_pending_receive_start("inst-a", "a.bin")
    );
    assert!(
        controller
            .model()
            .has_pending_receive_start("inst-a", "b.bin")
    );

    // An unrelated broadcast snapshot advancing revision must not wipe either in-flight fence.
    let unrelated = serde_json::json!({
        "version": 1,
        "snapshot": {
            "session_id": "session-1",
            "revision": 2,
            "shares": [],
            "receive_session": {
                "session_id": "rs:1",
                "state": "connected",
                "share_id": "share-1",
                "share_instance": "inst-a",
                "synthetic_root": "root",
                "current_directory": "root",
                "root_loaded": true
            },
            "receives": []
        }
    });
    receive(&controller.shared, &mut pending, &unrelated.to_string()).unwrap();
    assert!(
        controller
            .model()
            .has_pending_receive_start("inst-a", "a.bin")
    );
    assert!(
        controller
            .model()
            .has_pending_receive_start("inst-a", "b.bin")
    );

    // Reply for a.bin hands off atomically to the host transfer while keeping b.bin fenced.
    let ack_a = serde_json::json!({
        "download_transfer_id": op_a,
        "version": 1,
        "id": "1",
        "snapshot": {
            "session_id": "session-1",
            "revision": 3,
            "shares": [],
            "receive_session": {
                "session_id": "rs:1",
                "state": "connected",
                "share_id": "share-1",
                "share_instance": "inst-a",
                "synthetic_root": "root",
                "current_directory": "root",
                "root_loaded": true
            },
            "receives": [{
                "operation_id": op_a,
                "session_id": "rs:1",
                "share_instance": "inst-a",
                "name": "a.bin",
                "kind": "file",
                "target_path": "a.bin",
                "destination": "/tmp/downloads/a.bin",
                "destination_root": "/tmp/downloads",
                "state": "preparing"
            }]
        }
    });
    receive(&controller.shared, &mut pending, &ack_a.to_string()).unwrap();
    let after_a = controller.model();
    assert!(matches!(
        &after_a.action_events.latest().unwrap().result,
        Ok(crate::ActionAck::Download { transfer_id, .. }) if transfer_id == &op_a
    ));
    assert!(!after_a.has_pending_receive_start("inst-a", "a.bin"));
    assert!(after_a.has_pending_receive_start("inst-a", "b.bin"));
    assert_eq!(after_a.receives.len(), 1);
    assert!(after_a.receives[0].is_active());

    // An unchanged-revision reply (e.g. idempotent dedup) still clears b.bin's fence.
    let ack_b_same_rev = serde_json::json!({
        "download_transfer_id": "existing-transfer",
        "version": 1,
        "id": "2",
        "snapshot": {
            "session_id": "session-1",
            "revision": 3,
            "shares": [],
            "receives": []
        }
    });
    receive(
        &controller.shared,
        &mut pending,
        &ack_b_same_rev.to_string(),
    )
    .unwrap();
    assert!(
        !controller
            .model()
            .has_pending_receive_start("inst-a", "b.bin")
    );
    let model = controller.model();
    assert!(model.pending_receive_starts.is_empty());
    assert_eq!(
        model
            .action_events
            .accepted_downloads_since(&after_a.action_events)
            .collect::<Vec<_>>(),
        [("rs:1", "existing-transfer")]
    );
    assert_eq!(
        model
            .action_events
            .accepted_downloads_since(&model.action_events)
            .count(),
        0
    );
}

#[test]
fn unscoped_receive_launches_count_as_unfinished_work_until_represented_or_rejected() {
    let (controller, receiver) = test_controller();
    let mut pending = BTreeMap::new();
    seed_receive_session(&controller, &mut pending, &serde_json::json!([]));
    assert!(!controller.model().has_unfinished_work());

    let whole_op = controller
        .receive_download(ReceiveDownloadInput {
            session_id: "rs:1".into(),
            destination: "/tmp/downloads".into(),
            origin: crate::DownloadOrigin::Direct,
            selection: ReceiveSelection::All,
            display_name: Some("bundle".into()),
            display_kind: None,
            connectivity: None,
        })
        .unwrap();
    pending.insert(
        1,
        Request {
            id: "1".into(),
            command: receiver.try_recv().unwrap(),
        },
    );
    let _nodes_op = controller
        .receive_download(ReceiveDownloadInput {
            session_id: "rs:1".into(),
            destination: "/tmp/downloads".into(),
            origin: crate::DownloadOrigin::Checked { revision: 1 },
            selection: ReceiveSelection::Nodes {
                default_selected: false,
                include_directory_ids: vec!["d1".into()],
                include_file_ids: Vec::new(),
                exclude_directory_ids: Vec::new(),
                exclude_file_ids: Vec::new(),
            },
            display_name: Some("subset".into()),
            display_kind: None,
            connectivity: None,
        })
        .unwrap();
    pending.insert(
        2,
        Request {
            id: "2".into(),
            command: receiver.try_recv().unwrap(),
        },
    );

    let queued = controller.model();
    assert!(queued.has_active_receives());
    assert!(queued.unfinished_work().has_receives());
    assert!(queued.has_unfinished_work());
    assert_eq!(queued.pending_receive_starts.len(), 2);

    // Transient reconnect preserves pending launches because pump replays them.
    controller.shared.update(|draft| {
        draft.set_connection(Connection::Reconnecting("transient drop".into()));
    });
    assert!(controller.model().has_unfinished_work());
    controller.shared.update(|draft| {
        draft.set_connection(Connection::Connected);
    });

    // Rejecting request #2 clears its fence while #1 stays pending.
    receive(
        &controller.shared,
        &mut pending,
        r#"{"version":1,"id":"2","error":{"code":"share_stopped","message":"share ended"}}"#,
    )
    .unwrap();
    assert_eq!(controller.model().pending_receive_starts.len(), 1);
    assert!(controller.model().has_unfinished_work());

    // Accepted reply for #1 hands off atomically to the host-authoritative transfer.
    let ack_whole = serde_json::json!({
        "version": 1,
        "id": "1",
        "snapshot": {
            "session_id": "session-1",
            "revision": 2,
            "shares": [],
            "receives": [{
                "operation_id": whole_op,
                "session_id": "rs:1",
                "share_instance": "inst-a",
                "name": "bundle",
                "kind": "directory",
                "destination": "/tmp/downloads/bundle",
                "destination_root": "/tmp/downloads",
                "state": "preparing"
            }]
        }
    });
    receive(&controller.shared, &mut pending, &ack_whole.to_string()).unwrap();
    let represented = controller.model();
    assert!(represented.pending_receive_starts.is_empty());
    assert!(represented.has_active_receives());
    assert!(represented.has_unfinished_work());

    // Once the host transfer settles, unfinished work clears completely.
    let completed = serde_json::json!({
        "version": 1,
        "snapshot": {
            "session_id": "session-1",
            "revision": 3,
            "shares": [],
            "receives": [{
                "operation_id": whole_op,
                "session_id": "rs:1",
                "share_instance": "inst-a",
                "name": "bundle",
                "kind": "directory",
                "destination": "/tmp/downloads/bundle",
                "destination_root": "/tmp/downloads",
                "state": "completed"
            }]
        }
    });
    receive(&controller.shared, &mut pending, &completed.to_string()).unwrap();
    assert!(!controller.model().has_unfinished_work());

    // Even an error-free ack without a snapshot releases the local fence instead of leaking.
    assert!(
        controller
            .receive_download(ReceiveDownloadInput {
                session_id: "rs:1".into(),
                destination: "/tmp/downloads".into(),
                origin: crate::DownloadOrigin::Direct,
                selection: ReceiveSelection::All,
                display_name: None,
                display_kind: None,
                connectivity: None,
            })
            .is_some()
    );
    pending.insert(
        3,
        Request {
            id: "3".into(),
            command: receiver.try_recv().unwrap(),
        },
    );
    assert!(controller.model().has_unfinished_work());
    receive(
        &controller.shared,
        &mut pending,
        r#"{"version":1,"id":"3"}"#,
    )
    .unwrap();
    assert!(controller.model().pending_receive_starts.is_empty());
    assert!(!controller.model().has_unfinished_work());
}

fn receive_open_input(url: &str) -> ReceiveOpenInput {
    ReceiveOpenInput::Link {
        url: url.into(),
        separate_key: None,
        connectivity: ReceiveConnectivity::Auto,
    }
}

#[test]
fn stale_receive_open_replies_and_errors_never_clobber_newer_submission() {
    let (controller, receiver) = test_controller();
    let mut pending = BTreeMap::new();

    assert!(controller.receive_open(receive_open_input("https://example.test/s/old#k1")));
    let cmd_old = receiver.try_recv().unwrap();
    pending.insert(
        1,
        Request {
            id: "1".into(),
            command: cmd_old,
        },
    );

    assert!(controller.receive_open(receive_open_input("https://example.test/s/new#k2")));
    let cmd_new = receiver.try_recv().unwrap();
    let Command::ReceiveOpen {
        pending_id: new_id, ..
    } = &cmd_new
    else {
        panic!("expected ReceiveOpen");
    };
    let new_id = *new_id;
    pending.insert(
        2,
        Request {
            id: "2".into(),
            command: cmd_new,
        },
    );
    assert_eq!(
        controller.model().receive_open_request,
        ReceiveOpenRequest::Pending { id: new_id }
    );

    // Stale error from submission #1 must not clear Pending(#2) or surface #1's error.
    let before_stale_err = controller.model();
    receive(
        &controller.shared,
        &mut pending,
        r#"{"version":1,"id":"1","error":{"code":"invalid_receive_link","message":"stale link"}}"#,
    )
    .unwrap();
    assert!(Arc::ptr_eq(&before_stale_err, &controller.model()));
    assert_eq!(
        controller.model().receive_open_request,
        ReceiveOpenRequest::Pending { id: new_id }
    );

    // Re-insert another superseded request (#3) and verify a stale success reply for #2
    // does not prematurely unlock Pending(#3).
    assert!(controller.receive_open(receive_open_input("https://example.test/s/latest#k3")));
    let cmd_latest = receiver.try_recv().unwrap();
    let Command::ReceiveOpen {
        pending_id: latest_id,
        ..
    } = &cmd_latest
    else {
        panic!("expected ReceiveOpen");
    };
    let latest_id = *latest_id;
    pending.insert(
        3,
        Request {
            id: "3".into(),
            command: cmd_latest,
        },
    );

    let stale_ok = serde_json::json!({
        "version": 1,
        "id": "2",
        "snapshot": {
            "session_id": "session-1",
            "revision": 1,
            "shares": []
        }
    });
    receive(&controller.shared, &mut pending, &stale_ok.to_string()).unwrap();
    assert_eq!(
        controller.model().receive_open_request,
        ReceiveOpenRequest::Pending { id: latest_id }
    );

    // Reply for the active request (#3) settles it cleanly.
    receive(
        &controller.shared,
        &mut pending,
        r#"{"version":1,"id":"3","error":{"code":"invalid_receive_key","message":"wrong key"}}"#,
    )
    .unwrap();
    assert_eq!(
        controller.model().receive_open_request,
        ReceiveOpenRequest::Failed(Failure::new("invalid_receive_key", "wrong key"))
    );
}

#[test]
fn receive_close_session_prevents_stale_open_error_from_sticking() {
    let (controller, receiver) = test_controller();
    let mut pending = BTreeMap::new();

    assert!(controller.receive_open(receive_open_input("https://example.test/s/a")));
    pending.insert(
        1,
        Request {
            id: "1".into(),
            command: receiver.try_recv().unwrap(),
        },
    );
    assert!(controller.receive_close_session());
    pending.insert(
        2,
        Request {
            id: "2".into(),
            command: receiver.try_recv().unwrap(),
        },
    );
    assert_eq!(
        controller.model().receive_open_request,
        ReceiveOpenRequest::Idle
    );

    // Delayed error for the cancelled ReceiveOpen must not resurrect an error on the reset form.
    receive(
        &controller.shared,
        &mut pending,
        r#"{"version":1,"id":"1","error":{"code":"invalid_receive_key","message":"bad key"}}"#,
    )
    .unwrap();
    assert_eq!(
        controller.model().receive_open_request,
        ReceiveOpenRequest::Idle
    );

    receive(
        &controller.shared,
        &mut pending,
        r#"{"version":1,"id":"2","snapshot":{"session_id":"session-1","revision":1,"shares":[]}}"#,
    )
    .unwrap();
    assert_eq!(
        controller.model().receive_open_request,
        ReceiveOpenRequest::Idle
    );
}

#[test]
fn receive_open_replayed_after_reconnecting_still_settles_reply_and_error() {
    let (controller, receiver) = test_controller();
    let mut pending = BTreeMap::new();

    // Error path after transient disconnect + reconnect replay.
    assert!(controller.receive_open(receive_open_input("https://example.test/s/bad")));
    pending.insert(
        1,
        Request {
            id: "1".into(),
            command: receiver.try_recv().unwrap(),
        },
    );
    controller.shared.update(|draft| {
        draft.set_connection(Connection::Reconnecting("transient drop".into()));
    });
    assert!(controller.model().receive_open_request.is_pending());
    controller.shared.update(|draft| {
        draft.set_connection(Connection::Connected);
    });
    receive(
        &controller.shared,
        &mut pending,
        r#"{"version":1,"id":"1","error":{"code":"invalid_receive_link","message":"bad link"}}"#,
    )
    .unwrap();
    assert_eq!(
        controller.model().receive_open_request,
        ReceiveOpenRequest::Failed(Failure::new("invalid_receive_link", "bad link"))
    );

    // Success path after transient disconnect + reconnect replay.
    assert!(controller.receive_open(receive_open_input("https://example.test/s/good#k")));
    pending.insert(
        2,
        Request {
            id: "2".into(),
            command: receiver.try_recv().unwrap(),
        },
    );
    controller.shared.update(|draft| {
        draft.set_connection(Connection::Reconnecting("transient drop".into()));
    });
    controller.shared.update(|draft| {
        draft.set_connection(Connection::Connected);
    });
    receive(
        &controller.shared,
        &mut pending,
        r#"{"version":1,"id":"2","snapshot":{"session_id":"session-1","revision":1,"shares":[]}}"#,
    )
    .unwrap();
    assert_eq!(
        controller.model().receive_open_request,
        ReceiveOpenRequest::Idle
    );
}

#[test]
fn late_download_rejection_keeps_its_origin_once_after_reopen_and_replay() {
    let (controller, receiver) = test_controller();
    let mut pending = BTreeMap::new();
    seed_receive_session(&controller, &mut pending, &serde_json::json!([]));
    let origin = crate::DownloadOrigin::Checked { revision: 7 };
    let operation = controller
        .receive_download(ReceiveDownloadInput {
            origin,
            ..single_path_download("a.bin")
        })
        .unwrap();
    assert!(controller.receive_close_session());
    assert!(controller.receive_open(receive_open_input("https://example.test/s/a")));
    for id in 1..=3 {
        pending.insert(
            id,
            Request {
                id: id.to_string(),
                command: receiver.try_recv().unwrap(),
            },
        );
    }
    receive(
        &controller.shared,
        &mut pending,
        r#"{"version":1,"id":"2","snapshot":{"session_id":"session-1","revision":2,"shares":[]}}"#,
    )
    .unwrap();
    let reopened = serde_json::json!({
        "version": 1, "id": "3",
        "snapshot": {
            "session_id": "session-1", "revision": 3, "shares": [],
            "receive_session": {"session_id": "rs:2", "state": "connected", "share_instance": "inst-a"}
        }
    });
    receive(&controller.shared, &mut pending, &reopened.to_string()).unwrap();
    let before = controller.model();
    let rejected =
        r#"{"version":1,"id":"1","error":{"code":"invalid_selection","message":"rejected"}}"#;
    for _ in 0..2 {
        receive(&controller.shared, &mut pending, rejected).unwrap();
    }
    let after = controller.model();
    assert_eq!(after.receive_session.as_ref().unwrap().session_id, "rs:2");
    assert!(after.pending_receive_starts.is_empty());
    let mut events = after.action_events.since(&before.action_events);
    let event = events.next().unwrap();
    assert!(event.result.is_err());
    assert!(matches!(&event.action,
        crate::HostAction::Download { session_id, operation_id, origin: captured, .. }
            if session_id == "rs:1" && operation_id == &operation && *captured == origin
    ));
    assert!(events.next().is_none());
}

#[test]
fn download_retries_match_the_selection_and_session_across_new_operation_ids() {
    let (controller, receiver) = test_controller();
    drop(receiver);
    let rejected = |session_id: &str, path: &str| {
        let mut input = single_path_download(path);
        input.session_id = session_id.to_owned();
        assert!(controller.receive_download(input).is_none());
        controller
            .model()
            .action_events
            .latest()
            .unwrap()
            .action
            .clone()
    };
    let first = rejected("session-1", "a.bin");
    let retry = rejected("session-1", "a.bin");
    assert_ne!(first, retry);
    assert!(first.same_workflow(&retry));
    assert!(!first.same_workflow(&rejected("session-1", "b.bin")));
    assert!(!first.same_workflow(&rejected("session-2", "a.bin")));
}
