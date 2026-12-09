use crate::{
    COMMAND_QUEUE_CAPACITY, Command, Connection, Failure, ReceiveConnectivity,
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
        created_at_ms: 0,
        state: ReceiveTransferState::Paused,
        content_path: None,
        discovered_files: 1,
        discovered_bytes: 1024,
        published_files: 0,
        published_bytes: 0,
        completed_bytes: 0,
        restart_reusable_bytes: 0,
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
        name_adjustments_count: 0,
    }
}

fn download_input(session_id: &str, selection: ReceiveSelection) -> ReceiveDownloadInput {
    ReceiveDownloadInput {
        session_id: session_id.into(),
        destination: "/tmp/downloads".into(),
        selection,
        display_name: None,
        display_kind: None,
        connectivity: None,
    }
}

#[test]
fn receive_download_installs_fence_only_for_single_path_on_matching_session() {
    let (controller, receiver) = test_controller();
    controller.shared.update(|draft| {
        draft.write().receive_session = Some(connected_session("rs:1", "inst-a"));
    });

    // Multi-path, All, Nodes, and mismatched-session downloads never install a single-entry fence.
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
        let command = receiver.try_recv().unwrap();
        assert_eq!(command.pending_receive_id(), None);
        assert!(controller.model().pending_receive_starts.is_empty());
    }

    // Single-path download on the active session installs a scoped fence with matching pending_id.
    assert!(
        controller
            .receive_download(download_input(
                "rs:1",
                ReceiveSelection::Paths(vec!["docs/report.pdf".into()]),
            ))
            .is_some()
    );
    let command = receiver.try_recv().unwrap();
    let pending_id = command.pending_receive_id().expect("expected fence id");
    let model = controller.model();
    assert!(model.has_pending_receive_start("inst-a", "docs/report.pdf"));
    assert!(!model.has_pending_receive_start("inst-b", "docs/report.pdf"));
    assert_eq!(model.pending_receive_starts.len(), 1);
    assert!(model.pending_receive_starts.contains_key(&pending_id));
}

#[test]
fn receive_resume_and_redownload_install_fences_for_single_entry_transfers() {
    let (controller, receiver) = test_controller();
    controller.shared.update(|draft| {
        let model = draft.write();
        model.receives = vec![
            paused_transfer("op-file", "inst-a", "photos/cat.png"),
            paused_transfer("op-whole", "inst-a", ""),
        ];
    });

    assert!(controller.receive_resume("op-whole", None));
    assert_eq!(receiver.try_recv().unwrap().pending_receive_id(), None);
    assert!(controller.model().pending_receive_starts.is_empty());

    assert!(controller.receive_resume("op-file", Some(ReceiveConnectivity::RelayOnly)));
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
            .contains_key(&resume_id)
    );

    assert!(controller.receive_redownload("op-file", None));
    let redl_id = receiver
        .try_recv()
        .unwrap()
        .pending_receive_id()
        .expect("redownload fence");
    assert_ne!(resume_id, redl_id);
    assert_eq!(controller.model().pending_receive_starts.len(), 2);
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
    assert!(!controller.receive_resume("op-file", None));
    assert!(!controller.receive_redownload("op-file", None));
    assert!(controller.model().pending_receive_starts.is_empty());
    assert!(controller.model().command_error.is_some());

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

    controller.shared.update(|draft| {
        draft.set_connection(Connection::Closed(Ok(())));
    });
    assert!(controller.model().pending_receive_starts.is_empty());

    // Shutdown / disconnected commands never install fences either.
    controller.begin_shutdown();
    assert!(!controller.receive_resume("op-file", None));
    assert!(controller.model().pending_receive_starts.is_empty());
}

fn open_input(url: &str) -> ReceiveOpenInput {
    ReceiveOpenInput {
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
    assert!(
        controller
            .receive_download(download_input(
                "rs:1",
                ReceiveSelection::Paths(oversized_paths),
            ))
            .is_none()
    );
    assert!(receiver.try_recv().is_err());
    let model = controller.model();
    assert!(model.pending_receive_starts.is_empty());
    let error = model
        .command_error
        .as_ref()
        .expect("oversized download error");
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
