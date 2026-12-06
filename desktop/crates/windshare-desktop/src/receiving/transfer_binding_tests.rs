use super::{
    EntryTransferBadge, find_inline_single_file_transfer, has_single_file_source_changed_transfer,
    host_entry_transfer_badge, host_entry_transfer_badges, reconcile_inline_single_file_op,
    transfer_to_entry_badge,
};
use windshare_host::{
    Failure, Model, PendingReceiveTarget, ReceiveContinuation, ReceiveEntry, ReceiveEntryKind,
    ReceiveSession, ReceiveSessionState, ReceiveTransfer, ReceiveTransferKind,
    ReceiveTransferState,
};

fn single_file_session(share_instance: &str, state: ReceiveSessionState) -> ReceiveSession {
    ReceiveSession {
        session_id: "rs:1".into(),
        state,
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
        single_file: Some(ReceiveEntry {
            kind: ReceiveEntryKind::File,
            node_id: "f1".into(),
            name: "video.mp4".into(),
            canonical_path: "video.mp4".into(),
            size: Some(4_096),
            modified_at_ms: None,
        }),
        page_error: None,
        error: None,
    }
}

fn transfer(
    op_id: &str,
    share: &str,
    target: &str,
    state: ReceiveTransferState,
) -> ReceiveTransfer {
    ReceiveTransfer {
        operation_id: op_id.into(),
        receive_operation_id: String::new(),
        session_id: "rs:1".into(),
        share_instance: share.into(),
        retained: false,
        continuation: ReceiveContinuation::Ready,
        external_running: false,
        attention: String::new(),
        name: "video.mp4".into(),
        kind: ReceiveTransferKind::File,
        target_path: target.into(),
        destination: "/tmp/video.mp4".into(),
        destination_root: "/tmp".into(),
        destination_adjusted: false,
        created_at_ms: 0,
        state,
        content_path: None,
        discovered_files: 1,
        discovered_bytes: 4_096,
        published_files: 0,
        published_bytes: 0,
        completed_bytes: 0,
        restart_reusable_bytes: 0,
        bytes_per_second: 0,
        discovery_complete: true,
        counters_exact: true,
        source_omitted_entries: 0,
        has_source_drift: false,
        can_pause: state.is_active(),
        can_resume: false,
        can_redownload: false,
        can_discard: false,
        can_dismiss: !state.is_active(),
        error: None,
        item_failures: Vec::new(),
        omitted_item_failures: 0,
        name_adjustments_count: 0,
    }
}

#[test]
fn entry_badge_surfaces_needs_redownload_for_conflict_and_hides_cancelled_or_stopped() {
    let mut conflict = transfer(
        "dl-conflict",
        "inst-a",
        "a.bin",
        ReceiveTransferState::Failed,
    );
    conflict.can_redownload = true;
    conflict.error = Some(Failure {
        code: "receive_failed".into(),
        message: "conflict".into(),
        engine_code: Some("checkpoint_revision_conflict".into()),
        destination_binding: None,
        retry_after_ms: None,
        source_path: None,
        source_invalid_name: None,
        selection_collision: None,
        config_failure: None,
    });
    assert_eq!(
        transfer_to_entry_badge(&conflict),
        Some(EntryTransferBadge::NeedsRedownload {
            operation_id: "dl-conflict".into(),
        })
    );

    let mut paused_conflict =
        transfer("dl-paused", "inst-a", "b.bin", ReceiveTransferState::Paused);
    paused_conflict.can_resume = false;
    paused_conflict.can_redownload = true;
    assert_eq!(
        transfer_to_entry_badge(&paused_conflict),
        Some(EntryTransferBadge::NeedsRedownload {
            operation_id: "dl-paused".into(),
        })
    );

    let mut cancelled = transfer(
        "dl-cancel",
        "inst-a",
        "c.bin",
        ReceiveTransferState::Cancelled,
    );
    cancelled.can_redownload = true;
    assert_eq!(transfer_to_entry_badge(&cancelled), None);

    let mut stopped = transfer(
        "dl-stopped",
        "inst-a",
        "d.bin",
        ReceiveTransferState::Paused,
    );
    stopped.continuation = ReceiveContinuation::ShareStopped;
    assert_eq!(transfer_to_entry_badge(&stopped), None);

    let mut drift_exhausted =
        transfer("dl-drift", "inst-a", "e.bin", ReceiveTransferState::Partial);
    drift_exhausted.has_source_drift = true;
    drift_exhausted.continuation = ReceiveContinuation::SourceChanged;
    drift_exhausted.can_redownload = true;
    assert_eq!(
        transfer_to_entry_badge(&drift_exhausted),
        Some(EntryTransferBadge::NeedsNewLink {
            reveal_target: None,
        })
    );

    let mut drift_partial_dir = transfer(
        "dl-drift-dir",
        "inst-a",
        "photos",
        ReceiveTransferState::Partial,
    );
    drift_partial_dir.kind = ReceiveTransferKind::Directory;
    drift_partial_dir.destination = "/tmp/photos".into();
    drift_partial_dir.published_files = 3;
    drift_partial_dir.has_source_drift = true;
    drift_partial_dir.continuation = ReceiveContinuation::SourceChanged;
    assert_eq!(
        transfer_to_entry_badge(&drift_partial_dir),
        Some(EntryTransferBadge::NeedsNewLink {
            reveal_target: Some("/tmp/photos".into()),
        })
    );

    let mut drift_cancelled = drift_exhausted;
    drift_cancelled.state = ReceiveTransferState::Cancelled;
    assert_eq!(transfer_to_entry_badge(&drift_cancelled), None);

    let session = single_file_session("inst-a", ReceiveSessionState::Connected);
    let model = Model {
        receives: vec![
            transfer(
                "dl-done",
                "inst-a",
                "a.bin",
                ReceiveTransferState::Completed,
            ),
            conflict,
        ],
        ..Model::default()
    };
    assert_eq!(
        host_entry_transfer_badge(&model, &session, "a.bin"),
        Some(EntryTransferBadge::NeedsRedownload {
            operation_id: "dl-conflict".into(),
        })
    );
    let indexed = host_entry_transfer_badges(&model, &session);
    assert_eq!(
        indexed.get("a.bin"),
        Some(&EntryTransferBadge::NeedsRedownload {
            operation_id: "dl-conflict".into(),
        })
    );
}

#[test]
fn host_entry_transfer_badges_preserves_priority_and_share_scope() {
    let session = single_file_session("inst-a", ReceiveSessionState::Connected);
    let mut paused = transfer("dl-paused", "inst-a", "a.bin", ReceiveTransferState::Paused);
    paused.can_resume = true;
    let model = Model {
        receives: vec![
            transfer(
                "dl-done",
                "inst-a",
                "a.bin",
                ReceiveTransferState::Completed,
            ),
            paused,
            transfer(
                "dl-active",
                "inst-a",
                "a.bin",
                ReceiveTransferState::Downloading,
            ),
            transfer(
                "dl-other-share",
                "inst-b",
                "b.bin",
                ReceiveTransferState::Downloading,
            ),
            transfer(
                "dl-whole-share",
                "inst-a",
                "",
                ReceiveTransferState::Completed,
            ),
        ],
        ..Model::default()
    };

    let indexed = host_entry_transfer_badges(&model, &session);
    assert_eq!(indexed.len(), 1);
    assert_eq!(indexed.get("a.bin"), Some(&EntryTransferBadge::Downloading));
    assert_eq!(indexed.get("b.bin"), None);
    assert_eq!(
        indexed.get("a.bin").cloned(),
        host_entry_transfer_badge(&model, &session, "a.bin")
    );
}

#[test]
fn host_entry_transfer_badges_project_pending_receive_starts_across_empty_and_settled_rows() {
    let session = single_file_session("inst-a", ReceiveSessionState::Connected);
    let mut needs_new_link = transfer(
        "dl-drift",
        "inst-a",
        "drifted.bin",
        ReceiveTransferState::Partial,
    );
    needs_new_link.has_source_drift = true;
    needs_new_link.continuation = ReceiveContinuation::SourceChanged;

    // Pending starts project Downloading even before any ReceiveTransfer exists.
    let mut empty_receives = Model::default();
    empty_receives.pending_receive_starts.insert(
        1,
        PendingReceiveTarget {
            share_instance: "inst-a".into(),
            target_path: "fresh.bin".into(),
        },
    );
    empty_receives.pending_receive_starts.insert(
        2,
        PendingReceiveTarget {
            share_instance: "inst-other".into(),
            target_path: "other.bin".into(),
        },
    );
    let indexed = host_entry_transfer_badges(&empty_receives, &session);
    assert_eq!(
        indexed.get("fresh.bin"),
        Some(&EntryTransferBadge::Downloading)
    );
    assert_eq!(indexed.get("other.bin"), None);
    assert_eq!(
        host_entry_transfer_badge(&empty_receives, &session, "fresh.bin"),
        Some(EntryTransferBadge::Downloading)
    );
    assert_eq!(
        host_entry_transfer_badge(&empty_receives, &session, "other.bin"),
        None
    );

    // While pending, launch fence outranks NeedsNewLink; removing the fence immediately restores it.
    let mut with_drift = Model {
        receives: vec![needs_new_link],
        ..Model::default()
    };
    with_drift.pending_receive_starts.insert(
        3,
        PendingReceiveTarget {
            share_instance: "inst-a".into(),
            target_path: "drifted.bin".into(),
        },
    );
    assert_eq!(
        host_entry_transfer_badge(&with_drift, &session, "drifted.bin"),
        Some(EntryTransferBadge::Downloading)
    );
    assert_eq!(
        host_entry_transfer_badges(&with_drift, &session).get("drifted.bin"),
        Some(&EntryTransferBadge::Downloading)
    );

    with_drift.pending_receive_starts.remove(&3);
    assert_eq!(
        host_entry_transfer_badge(&with_drift, &session, "drifted.bin"),
        Some(EntryTransferBadge::NeedsNewLink {
            reveal_target: None,
        })
    );
    assert_eq!(
        host_entry_transfer_badges(&with_drift, &session).get("drifted.bin"),
        Some(&EntryTransferBadge::NeedsNewLink {
            reveal_target: None,
        })
    );
}

#[test]
fn reconcile_inline_single_file_op_latches_reopen_dedup_and_completion() {
    let session = single_file_session("inst-a", ReceiveSessionState::Connected);

    // 1. Reopening a single-file link while a transfer is active latches its op ID,
    // and keeps it latched once it completes on a later snapshot.
    let active = transfer(
        "dl-1",
        "inst-a",
        "video.mp4",
        ReceiveTransferState::Downloading,
    );
    let active_model = Model {
        receive_session: Some(session.clone()),
        receives: vec![active],
        ..Model::default()
    };
    let latched = reconcile_inline_single_file_op(None, &Model::default(), &active_model);
    assert_eq!(latched.as_deref(), Some("dl-1"));

    let completed = transfer(
        "dl-1",
        "inst-a",
        "video.mp4",
        ReceiveTransferState::Completed,
    );
    let completed_model = Model {
        receive_session: Some(session.clone()),
        receives: vec![completed],
        ..Model::default()
    };
    assert_eq!(
        reconcile_inline_single_file_op(latched.as_deref(), &active_model, &completed_model)
            .as_deref(),
        Some("dl-1")
    );
    assert_eq!(
        find_inline_single_file_transfer(latched.as_deref(), &completed_model, &session)
            .map(|t| t.operation_id.as_str()),
        Some("dl-1")
    );

    // 2. Host deduplicating a new client op ID into an existing op that completes in one tick
    // still latches the host op ID so inline UI stays on Completed and toast is suppressed.
    let paused = transfer(
        "retained:abc",
        "inst-a",
        "video.mp4",
        ReceiveTransferState::Paused,
    );
    let prev_paused = Model {
        receive_session: Some(session.clone()),
        receives: vec![paused],
        ..Model::default()
    };
    let fast_done = Model {
        receive_session: Some(session.clone()),
        receives: vec![transfer(
            "retained:abc",
            "inst-a",
            "video.mp4",
            ReceiveTransferState::Completed,
        )],
        ..Model::default()
    };
    assert_eq!(
        reconcile_inline_single_file_op(Some("receive-99"), &prev_paused, &fast_done).as_deref(),
        Some("retained:abc")
    );

    // 3. Reopening a link for a share that was already completed earlier does NOT attach stale history.
    assert_eq!(
        reconcile_inline_single_file_op(None, &completed_model, &completed_model),
        None
    );

    // 4. Stopped paused transfer stays attached inline instead of disappearing when recovery flags clear.
    let mut stopped_paused = transfer("dl-p", "inst-a", "video.mp4", ReceiveTransferState::Paused);
    stopped_paused.continuation = ReceiveContinuation::ShareStopped;
    let stopped_session = single_file_session("inst-a", ReceiveSessionState::Stopped);
    let stopped_model = Model {
        receive_session: Some(stopped_session.clone()),
        receives: vec![stopped_paused],
        ..Model::default()
    };
    assert_eq!(
        find_inline_single_file_transfer(None, &stopped_model, &stopped_session)
            .map(|t| t.operation_id.as_str()),
        Some("dl-p")
    );

    // 5. Discarding a bound transfer clears the stale op ID cleanly.
    let empty_model = Model {
        receive_session: Some(session),
        receives: Vec::new(),
        ..Model::default()
    };
    assert_eq!(
        reconcile_inline_single_file_op(Some("dl-p"), &stopped_model, &empty_model),
        None
    );
}

#[test]
fn find_inline_single_file_transfer_keeps_in_session_source_changed_and_skips_retained() {
    let session = single_file_session("inst-a", ReceiveSessionState::Connected);

    // Resumable retained downloads belong to the top resume banner, not inline attachment.
    let mut resumable = transfer(
        "retained:resumable",
        "inst-a",
        "video.mp4",
        ReceiveTransferState::Paused,
    );
    resumable.retained = true;
    resumable.can_resume = true;
    let resumable_model = Model {
        receive_session: Some(session.clone()),
        receives: vec![resumable.clone()],
        ..Model::default()
    };
    assert_eq!(
        find_inline_single_file_transfer(None, &resumable_model, &session),
        None
    );

    // In-session SourceChanged transfers stay attached inline after their scratch
    // container is retired so the stage shows new-link/dismiss actions.
    let mut live_drift = transfer(
        "dl-drift",
        "inst-a",
        "video.mp4",
        ReceiveTransferState::Partial,
    );
    live_drift.has_source_drift = true;
    live_drift.continuation = ReceiveContinuation::SourceChanged;
    live_drift.can_dismiss = true;

    let mut other_share_drift = live_drift.clone();
    other_share_drift.operation_id = "dl-other".into();
    other_share_drift.share_instance = "inst-b".into();

    let drift_model = Model {
        receive_session: Some(session.clone()),
        receives: vec![other_share_drift, resumable, live_drift],
        ..Model::default()
    };
    assert_eq!(
        find_inline_single_file_transfer(None, &drift_model, &session)
            .map(|item| item.operation_id.as_str()),
        Some("dl-drift")
    );
    assert_eq!(
        reconcile_inline_single_file_op(None, &Model::default(), &drift_model).as_deref(),
        Some("dl-drift")
    );

    // Dismissing the latched SourceChanged record clears inline_transfer_op cleanly.
    let after_dismiss = Model {
        receive_session: Some(session),
        receives: Vec::new(),
        ..Model::default()
    };
    assert_eq!(
        reconcile_inline_single_file_op(Some("dl-drift"), &drift_model, &after_dismiss),
        None
    );
}

#[test]
fn has_single_file_source_changed_transfer_only_matches_active_single_file_drift() {
    let session = single_file_session("inst-a", ReceiveSessionState::Connected);

    let mut drift_failed = transfer(
        "dl-drift",
        "inst-a",
        "video.mp4",
        ReceiveTransferState::Failed,
    );
    drift_failed.continuation = ReceiveContinuation::SourceChanged;
    drift_failed.has_source_drift = true;

    let mut drift_partial = drift_failed.clone();
    drift_partial.operation_id = "dl-partial".into();
    drift_partial.state = ReceiveTransferState::Partial;

    let mut drift_cancelled = drift_failed.clone();
    drift_cancelled.operation_id = "dl-cancelled".into();
    drift_cancelled.state = ReceiveTransferState::Cancelled;

    let mut normal_failed = transfer(
        "dl-net-err",
        "inst-a",
        "video.mp4",
        ReceiveTransferState::Failed,
    );
    normal_failed.continuation = ReceiveContinuation::Ready;

    let mut stopped = transfer(
        "dl-stopped",
        "inst-a",
        "video.mp4",
        ReceiveTransferState::Failed,
    );
    stopped.continuation = ReceiveContinuation::ShareStopped;

    let mut other_share = drift_failed.clone();
    other_share.operation_id = "dl-other".into();
    other_share.share_instance = "inst-b".into();

    let model_with = |receives: Vec<ReceiveTransfer>| Model {
        receive_session: Some(session.clone()),
        receives,
        ..Model::default()
    };

    assert!(has_single_file_source_changed_transfer(
        Some("dl-drift"),
        &model_with(vec![drift_failed.clone()]),
        &session,
    ));
    assert!(has_single_file_source_changed_transfer(
        None,
        &model_with(vec![drift_partial]),
        &session,
    ));
    assert!(!has_single_file_source_changed_transfer(
        Some("dl-cancelled"),
        &model_with(vec![drift_cancelled]),
        &session,
    ));
    assert!(!has_single_file_source_changed_transfer(
        Some("dl-net-err"),
        &model_with(vec![normal_failed]),
        &session,
    ));
    assert!(!has_single_file_source_changed_transfer(
        Some("dl-stopped"),
        &model_with(vec![stopped]),
        &session,
    ));
    assert!(!has_single_file_source_changed_transfer(
        None,
        &model_with(vec![other_share]),
        &session,
    ));

    // Explorer sessions must never latch single-file source-changed state.
    let mut explorer_session = session;
    explorer_session.single_file = None;
    assert!(!has_single_file_source_changed_transfer(
        Some("dl-drift"),
        &Model {
            receive_session: Some(explorer_session.clone()),
            receives: vec![drift_failed],
            ..Model::default()
        },
        &explorer_session,
    ));
}
