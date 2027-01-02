use crate::{
    COMMAND_QUEUE_CAPACITY, Command, Connection, Failure, PendingReceiveStart, ReceiveConnectivity,
    ReceiveDownloadInput, ReceiveOpenInput, ReceiveOpenRequest, ReceiveSelection, ReceiveSession,
    ReceiveSessionState, ReceiveTransfer, ReceiveTransferKind, ReceiveTransferState,
    supershare::tests::test_controller,
};
use std::sync::Arc;

fn connected_session(session_id: &str, share_instance: &str) -> ReceiveSession {
    ReceiveSession {
        session_id: session_id.into(),
        state: ReceiveSessionState::Connected,
        share_id: "share-1".into(),
        connectivity: None,
        share_instance: share_instance.into(),
        synthetic_root: "root".into(),
        content_path: None,
        breadcrumbs: Vec::new(),
        current_directory: "root".into(),
        page_index: 0,
        page_count: 1,
        root_loaded: true,
        browse_loading: None,
        omitted_count: 0,
        entries: Vec::new(),
        single_file: None,
        single_file_source_changed: false,
        page_error: None,
        error: None,
    }
}

fn paused_transfer(operation_id: &str, share_instance: &str, target_path: &str) -> ReceiveTransfer {
    ReceiveTransfer {
        operation_id: operation_id.into(),
        receive_operation_id: String::new(),
        session_id: "rs:1".into(),
        share_instance: share_instance.into(),
        retained: false,
        continuation: crate::ReceiveContinuation::Ready,
        external_running: false,
        attention: String::new(),
        name: "file.bin".into(),
        kind: ReceiveTransferKind::File,
        target_path: target_path.into(),
        destination: "/tmp/file.bin".into(),
        destination_root: "/tmp".into(),
        destination_adjusted: false,
        attempt: 1,
        started_attempt: 1,
        created_at_ms: 0,
        state: ReceiveTransferState::Paused,
        content_path: None,
        discovered_files: 1,
        discovered_bytes: 1024,
        published_files: 0,
        published_bytes: 0,
        completed_bytes: 0,
        pending_resume_bytes: 0,
        restart_reusable_bytes: 0,
        unverified_bytes: 0,
        checkpoint_progress: crate::ReceiveCheckpointProgress::Unknown,
        discard_prompt: None,
        bytes_per_second: 0,
        discovery_complete: true,
        counters_exact: true,
        source_omitted_entries: 0,
        has_source_drift: false,
        can_pause: false,
        can_resume: true,
        can_redownload: true,
        can_discard: false,
        can_dismiss: true,
        error: None,
        cleanup_error: None,
        cleanup_scope: None,
        item_failures: Vec::new(),
        omitted_item_failures: 0,
        conflict_pages: None,
        name_adjustments_count: 0,
    }
}

fn download_input(session_id: &str, selection: ReceiveSelection) -> ReceiveDownloadInput {
    ReceiveDownloadInput {
        origin: crate::DownloadOrigin::Direct,
        session_id: session_id.into(),
        destination: "/tmp/downloads".into(),
        selection,
        display_name: None,
        display_kind: None,
        connectivity: None,
    }
}

#[test]
fn receive_download_tracks_all_launches_and_scopes_entry_badge_to_single_path() {
    let (controller, receiver) = test_controller();
    controller.shared.update(|draft| {
        draft.write().receive_session = Some(connected_session("rs:1", "inst-a"));
    });
    assert!(!controller.model().has_active_receives());
    assert!(!controller.model().has_unfinished_work());

    // Whole-share, multi-path, node-selection, and mismatched-session downloads all install
    // unscoped pending launch fences so unfinished work stays accurate without faking row badges.
    let mut expected_count = 0_usize;
    for (sid, selection) in [
        ("rs:1", ReceiveSelection::All),
        (
            "rs:1",
            ReceiveSelection::Paths(vec!["a.bin".into(), "b.bin".into()]),
        ),
        (
            "rs:1",
            ReceiveSelection::Nodes {
                default_selected: false,
                include_directory_ids: vec!["d1".into()],
                include_file_ids: Vec::new(),
                exclude_directory_ids: Vec::new(),
                exclude_file_ids: vec!["f1".into()],
            },
        ),
        ("rs:other", ReceiveSelection::Paths(vec!["a.bin".into()])),
    ] {
        assert!(
            controller
                .receive_download(download_input(sid, selection))
                .is_some()
        );
        expected_count += 1;
        let command = receiver.try_recv().unwrap();
        let pending_id = command.pending_receive_id().expect("expected pending id");
        let model = controller.model();
        assert_eq!(model.pending_receive_starts.len(), expected_count);
        assert_eq!(
            model.pending_receive_starts.get(&pending_id),
            Some(&PendingReceiveStart::Unscoped)
        );
        assert!(model.has_active_receives());
        assert!(model.unfinished_work().has_receives());
        assert!(!model.has_pending_receive_start("inst-a", "a.bin"));
    }

    // Single-path download on the active session additionally binds an Explorer entry target.
    assert!(
        controller
            .receive_download(download_input(
                "rs:1",
                ReceiveSelection::Paths(vec!["docs/report.pdf".into()]),
            ))
            .is_some()
    );
    expected_count += 1;
    let command = receiver.try_recv().unwrap();
    let pending_id = command.pending_receive_id().expect("expected fence id");
    let model = controller.model();
    assert!(model.has_active_receives());
    assert!(model.has_pending_receive_start("inst-a", "docs/report.pdf"));
    assert!(!model.has_pending_receive_start("inst-b", "docs/report.pdf"));
    assert_eq!(model.pending_receive_starts.len(), expected_count);
    assert!(
        model
            .pending_receive_starts
            .get(&pending_id)
            .and_then(PendingReceiveStart::entry)
            .is_some()
    );
}

#[test]
fn receive_resume_and_redownload_track_all_restarts_and_scope_single_entries() {
    let (controller, receiver) = test_controller();
    controller.shared.update(|draft| {
        let model = draft.write();
        model.receives = vec![
            paused_transfer("op-file", "inst-a", "photos/cat.png"),
            paused_transfer("op-whole", "inst-a", ""),
        ];
    });
    assert!(!controller.model().has_active_receives());

    assert!(controller.receive_resume(crate::TransferLaunch::from_transfers("op-whole"), None));
    let whole_resume_id = receiver
        .try_recv()
        .unwrap()
        .pending_receive_id()
        .expect("whole resume fence");
    assert_eq!(
        controller
            .model()
            .pending_receive_starts
            .get(&whole_resume_id),
        Some(&PendingReceiveStart::Unscoped)
    );
    assert!(controller.model().has_active_receives());
    assert!(
        !controller
            .model()
            .has_pending_receive_start("inst-a", "photos/cat.png")
    );

    assert!(controller.receive_redownload(
        crate::TransferLaunch::from_transfers("op-whole"),
        crate::DiscardIntent::if_no_progress(String::new()),
        None
    ));
    let whole_redl_id = receiver
        .try_recv()
        .unwrap()
        .pending_receive_id()
        .expect("whole redownload fence");
    assert_ne!(whole_resume_id, whole_redl_id);
    assert_eq!(
        controller
            .model()
            .pending_receive_starts
            .get(&whole_redl_id),
        Some(&PendingReceiveStart::Unscoped)
    );

    assert!(controller.receive_resume(
        crate::TransferLaunch::from_transfers("op-file"),
        Some(ReceiveConnectivity::RelayOnly)
    ));
    let resume_id = receiver
        .try_recv()
        .unwrap()
        .pending_receive_id()
        .expect("resume fence");
    assert!(
        controller
            .model()
            .has_pending_receive_start("inst-a", "photos/cat.png")
    );
    assert!(
        controller
            .model()
            .pending_receive_starts
            .get(&resume_id)
            .and_then(PendingReceiveStart::entry)
            .is_some()
    );

    assert!(controller.receive_redownload(
        crate::TransferLaunch::from_transfers("op-file"),
        crate::DiscardIntent::if_no_progress(String::new()),
        None
    ));
    let redl_id = receiver
        .try_recv()
        .unwrap()
        .pending_receive_id()
        .expect("redownload fence");
    assert_ne!(resume_id, redl_id);
    assert_eq!(controller.model().pending_receive_starts.len(), 4);
}

#[test]
fn enqueue_failures_and_closed_connection_never_strand_pending_receive_fences() {
    let (controller, receiver) = test_controller();
    controller.shared.update(|draft| {
        let model = draft.write();
        model.receive_session = Some(connected_session("rs:1", "inst-a"));
        model.receives = vec![paused_transfer("op-file", "inst-a", "a.bin")];
    });

    // Saturate the bounded queue so enqueue returns QueueFull.
    for _ in 0..COMMAND_QUEUE_CAPACITY {
        controller.refresh_preferences();
    }
    assert!(
        controller
            .receive_download(download_input(
                "rs:1",
                ReceiveSelection::Paths(vec!["a.bin".into()]),
            ))
            .is_none()
    );
    assert!(!controller.receive_resume(crate::TransferLaunch::from_transfers("op-file"), None));
    assert!(!controller.receive_redownload(
        crate::TransferLaunch::from_transfers("op-file"),
        crate::DiscardIntent::if_no_progress(String::new()),
        None
    ));
    assert!(controller.model().pending_receive_starts.is_empty());
    assert!(!controller.model().has_unfinished_work());
    assert!(
        controller
            .model()
            .action_events
            .latest()
            .unwrap()
            .result
            .is_err()
    );

    // Drain queue, install a fence, and verify Closing / Closed clears it cleanly.
    while receiver.try_recv().is_ok() {}
    assert!(
        controller
            .receive_download(download_input(
                "rs:1",
                ReceiveSelection::Paths(vec!["a.bin".into()]),
            ))
            .is_some()
    );
    assert!(
        controller
            .model()
            .has_pending_receive_start("inst-a", "a.bin")
    );
    assert!(controller.model().has_unfinished_work());

    controller.shared.update(|draft| {
        draft.set_connection(Connection::Closed(Ok(())));
    });
    assert!(controller.model().pending_receive_starts.is_empty());
    assert!(!controller.model().has_unfinished_work());

    // Shutdown / disconnected commands never install fences either.
    controller.begin_shutdown();
    assert!(!controller.receive_resume(crate::TransferLaunch::from_transfers("op-file"), None));
    assert!(controller.model().pending_receive_starts.is_empty());
    assert!(!controller.model().has_unfinished_work());
}

fn open_input(url: &str) -> ReceiveOpenInput {
    ReceiveOpenInput::Link {
        url: url.into(),
        separate_key: None,
        connectivity: ReceiveConnectivity::Auto,
    }
}

#[test]
fn receive_open_request_lifecycle_and_connection_transitions() {
    let (controller, receiver) = test_controller();
    assert_eq!(
        controller.model().receive_open_request,
        ReceiveOpenRequest::Idle
    );

    // Enqueueing ReceiveOpen installs Pending with a correlated local ID.
    assert!(controller.receive_open(open_input("https://example.test/s/a#k1")));
    let Command::ReceiveOpen {
        pending_id: first_id,
        ..
    } = receiver.try_recv().unwrap()
    else {
        panic!("expected ReceiveOpen command");
    };
    assert_eq!(
        controller.model().receive_open_request,
        ReceiveOpenRequest::Pending { id: first_id }
    );
    assert!(controller.model().receive_open_request.is_pending());

    // clear_receive_open_error is a no-op while Pending (does not mutate or drop Pending).
    let before_clear = controller.model();
    controller.clear_receive_open_error();
    assert!(Arc::ptr_eq(&before_clear, &controller.model()));

    // A newer receive_open supersedes with a strictly distinct pending ID.
    assert!(controller.receive_open(open_input("https://example.test/s/b#k2")));
    let Command::ReceiveOpen {
        pending_id: second_id,
        ..
    } = receiver.try_recv().unwrap()
    else {
        panic!("expected second ReceiveOpen command");
    };
    assert_ne!(first_id, second_id);
    assert_eq!(
        controller.model().receive_open_request,
        ReceiveOpenRequest::Pending { id: second_id }
    );

    // Transient Reconnecting preserves Pending so replayed commands still settle.
    controller.shared.update(|draft| {
        draft.set_connection(Connection::Reconnecting("socket lost".into()));
    });
    assert_eq!(
        controller.model().receive_open_request,
        ReceiveOpenRequest::Pending { id: second_id }
    );

    // Permanent Closed clears Pending to Idle so the model never remains stuck pending.
    controller.shared.update(|draft| {
        draft.set_connection(Connection::Closed(Ok(())));
    });
    assert_eq!(
        controller.model().receive_open_request,
        ReceiveOpenRequest::Idle
    );

    // receive_close_session resets Pending back to Idle immediately.
    controller.shared.update(|draft| {
        draft.set_connection(Connection::Connected);
    });
    assert!(controller.receive_open(open_input("https://example.test/s/c#k3")));
    let _ = receiver.try_recv().unwrap();
    assert!(controller.model().receive_open_request.is_pending());
    assert!(controller.receive_close_session());
    assert!(matches!(
        receiver.try_recv().unwrap(),
        Command::ReceiveCloseSession
    ));
    assert_eq!(
        controller.model().receive_open_request,
        ReceiveOpenRequest::Idle
    );

    // Closed preserves an already-surfaced Failed error; clear_receive_open_error clears it.
    controller.begin_shutdown();
    assert!(!controller.receive_open(open_input("https://example.test/s/d#k4")));
    assert_eq!(
        controller.model().receive_open_request,
        ReceiveOpenRequest::Failed(Failure::from("WindShare is closing".to_owned()))
    );
    controller.shared.update(|draft| {
        draft.set_connection(Connection::Closed(Ok(())));
    });
    assert!(controller.model().receive_open_request.error().is_some());
    controller.clear_receive_open_error();
    assert_eq!(
        controller.model().receive_open_request,
        ReceiveOpenRequest::Idle
    );
}

#[test]
fn oversized_receive_commands_fail_locally_with_semantic_failure_codes() {
    let (controller, receiver) = test_controller();
    controller.shared.update(|draft| {
        draft.write().receive_session = Some(connected_session("rs:1", "inst-a"));
    });

    let oversized_paths: Vec<String> = (0..1024)
        .map(|index| format!("{index}/{}file.bin", "deep/".repeat(60)))
        .collect();
    let origin = crate::DownloadOrigin::Checked { revision: 8 };
    let input = ReceiveDownloadInput {
        origin,
        ..download_input("rs:1", ReceiveSelection::Paths(oversized_paths))
    };
    assert!(controller.receive_download(input).is_none());
    assert!(receiver.try_recv().is_err());
    let model = controller.model();
    assert!(model.pending_receive_starts.is_empty());
    let event = model.action_events.latest().unwrap();
    assert!(
        matches!(event.action, crate::HostAction::Download { origin: captured, .. } if captured == origin)
    );
    let error = &event
        .result
        .as_ref()
        .expect_err("oversized download error")
        .failure;
    assert_eq!(error.code, Failure::CODE_RECEIVE_SELECTION_TOO_LARGE);
    assert!(error.message.contains("download"));
    assert!(!error.message.contains("share"));

    assert!(!controller.receive_open(open_input(&"a".repeat(300 * 1024))));
    assert!(receiver.try_recv().is_err());
    let open_error = controller
        .model()
        .receive_open_request
        .error()
        .expect("oversized open error")
        .clone();
    assert_eq!(open_error.code, Failure::CODE_REQUEST_TOO_LARGE);
    assert!(!open_error.message.contains("share"));
}

#[test]
fn retry_submits_only_the_failed_session_identity() {
    let (controller, receiver) = test_controller();
    assert!(controller.receive_open(ReceiveOpenInput::Retry {
        session_id: "rs:42".into()
    }));
    let request = receiver.try_recv().unwrap();
    assert_eq!(
        serde_json::to_value(request).unwrap(),
        serde_json::json!({
            "command": "receive_retry_session", "receive": {"session_id": "rs:42"}
        })
    );
    assert!(controller.model().receive_open_request.is_pending());
}
