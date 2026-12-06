use super::*;
use crate::{ReceiveDownloadInput, ReceiveSelection, supershare::tests::test_controller};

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

fn single_path_download(path: &str) -> ReceiveDownloadInput {
    ReceiveDownloadInput {
        session_id: "rs:1".into(),
        destination: "/tmp/downloads".into(),
        selection: ReceiveSelection::Paths(vec![path.into()]),
        display_name: Some(path.into()),
        display_kind: None,
        connectivity: None,
    }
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
            model.command_error.as_ref().map(|e| e.code.as_str()),
            Some("receive_needs_new_link")
        );
    }

    // Rejected resume and redownload commands also clear their entry fences immediately.
    assert!(controller.receive_resume("dl-paused", None));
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
            .command_error
            .as_ref()
            .map(|e| e.code.as_str()),
        Some("share_stopped")
    );

    assert!(controller.receive_redownload("dl-paused", None));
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
    assert!(controller.model().pending_receive_starts.is_empty());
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
    assert!(!after_a.has_pending_receive_start("inst-a", "a.bin"));
    assert!(after_a.has_pending_receive_start("inst-a", "b.bin"));
    assert_eq!(after_a.receives.len(), 1);
    assert!(after_a.receives[0].is_active());

    // An unchanged-revision reply (e.g. idempotent dedup) still clears b.bin's fence.
    let ack_b_same_rev = serde_json::json!({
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
    assert!(controller.model().pending_receive_starts.is_empty());
}
