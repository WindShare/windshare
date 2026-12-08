use super::{
    ReceiveBreadcrumb, ReceiveContinuation, ReceiveEntry, ReceiveEntryKind, ReceivePageError,
    ReceiveRecoveryIntent, ReceiveSession, ReceiveSessionState, ReceiveTransfer,
    ReceiveTransferKind, ReceiveTransferState,
};
use crate::Failure;

fn sample_transfer(state: ReceiveTransferState, error: Option<Failure>) -> ReceiveTransfer {
    ReceiveTransfer {
        operation_id: "rx-1".into(),
        receive_operation_id: String::new(),
        session_id: "sess-1".into(),
        share_instance: "inst-1".into(),
        retained: false,
        continuation: ReceiveContinuation::Ready,
        external_running: false,
        attention: String::new(),
        name: "archive.tar".into(),
        kind: ReceiveTransferKind::File,
        target_path: String::new(),
        destination: String::new(),
        destination_root: "C:/Downloads".into(),
        destination_adjusted: false,
        created_at_ms: 0,
        state,
        content_path: None,
        discovered_files: 1,
        discovered_bytes: 1_000,
        published_files: 0,
        published_bytes: 0,
        completed_bytes: 500,
        restart_reusable_bytes: 500,
        bytes_per_second: 0,
        discovery_complete: true,
        counters_exact: true,
        source_omitted_entries: 0,
        has_source_drift: false,
        can_pause: state.is_active(),
        can_resume: matches!(
            state,
            ReceiveTransferState::Paused
                | ReceiveTransferState::Failed
                | ReceiveTransferState::Partial
        ),
        can_redownload: !state.is_active(),
        can_discard: !state.is_active(),
        can_dismiss: state == ReceiveTransferState::Completed,
        error,
        cleanup_error: None,
        item_failures: Vec::new(),
        omitted_item_failures: 0,
        name_adjustments_count: 0,
    }
}

#[test]
fn fault_paused_transfer_needs_attention_while_user_pause_does_not() {
    let user_paused = sample_transfer(ReceiveTransferState::Paused, None);
    assert!(!user_paused.is_fault_paused());
    assert!(!user_paused.needs_attention());
    assert_eq!(user_paused.recovery_intent(), ReceiveRecoveryIntent::Resume);

    let disk_full_paused = sample_transfer(
        ReceiveTransferState::Paused,
        Some(Failure {
            code: "receive_failed".into(),
            message: "receive fault: output/output-pause/no-space".into(),
            engine_code: Some("output_no_space".into()),
            destination_binding: None,
            retry_after_ms: None,
            source_path: None,
            source_invalid_name: None,
            selection_collision: None,
            config_failure: None,
        }),
    );
    assert!(disk_full_paused.is_fault_paused());
    assert!(disk_full_paused.needs_attention());
    assert_eq!(
        disk_full_paused.recovery_intent(),
        ReceiveRecoveryIntent::Resume
    );

    let failed = sample_transfer(ReceiveTransferState::Failed, None);
    assert!(!failed.is_fault_paused());
    assert!(failed.needs_attention());

    let completed = sample_transfer(ReceiveTransferState::Completed, None);
    assert!(!completed.is_fault_paused());
    assert!(!completed.needs_attention());
}

#[test]
fn reusable_progress_protects_resumable_transfers_and_skips_uncontinuable_ones() {
    // Resumable directory pause with published files still needs confirmation even
    // when staged bytes are zero, because discarding erases the delivery manifest.
    let mut paused_dir = sample_transfer(ReceiveTransferState::Paused, None);
    paused_dir.kind = ReceiveTransferKind::Directory;
    paused_dir.published_files = 50;
    paused_dir.published_bytes = 50_000;
    paused_dir.completed_bytes = 50_000;
    paused_dir.restart_reusable_bytes = 0;
    paused_dir.can_discard = true;
    assert!(paused_dir.has_reusable_progress());

    // Cross-restart retained transfer waiting to reopen the original link is still resumable.
    let mut reopen_needed = paused_dir.clone();
    reopen_needed.retained = true;
    reopen_needed.continuation = ReceiveContinuation::ReopenNeeded;
    assert!(reopen_needed.has_reusable_progress());

    // Non-cleanup needs_attention transfer keeps confirmation so users can inspect before discarding,
    // while still disabling resume/redownload recovery actions.
    let mut attention = paused_dir.clone();
    attention.state = ReceiveTransferState::Failed;
    attention.attention = "destination-ownership-unknown".into();
    assert!(!attention.is_cleanup_pending());
    assert!(attention.has_reusable_progress());
    assert_eq!(attention.recovery_intent(), ReceiveRecoveryIntent::None);

    // Mid-cleanup transfers have already started retirement: allow one-click Retry cleanup without
    // re-prompting about partial progress loss, and disable all recovery actions.
    let mut cleanup_pending = paused_dir.clone();
    cleanup_pending.state = ReceiveTransferState::Failed;
    cleanup_pending.attention = ReceiveTransfer::ATTENTION_CLEANUP_PENDING.into();
    assert!(cleanup_pending.is_cleanup_pending());
    assert!(!cleanup_pending.has_reusable_progress());
    assert_eq!(
        cleanup_pending.recovery_intent(),
        ReceiveRecoveryIntent::None
    );

    // SourceChanged with published files cannot be resumed on this link; discard never
    // removes published files, so cleanup must not warn about losing reusable progress.
    let mut source_changed = paused_dir.clone();
    source_changed.state = ReceiveTransferState::Partial;
    source_changed.has_source_drift = true;
    source_changed.continuation = ReceiveContinuation::SourceChanged;
    source_changed.can_resume = false;
    source_changed.can_redownload = false;
    assert!(!source_changed.has_reusable_progress());

    // ShareStopped holds no reusable progress even when historical bytes were recorded.
    let mut share_stopped = paused_dir;
    share_stopped.state = ReceiveTransferState::Failed;
    share_stopped.continuation = ReceiveContinuation::ShareStopped;
    share_stopped.can_resume = false;
    share_stopped.can_redownload = false;
    assert!(!share_stopped.has_reusable_progress());
}

#[test]
fn uncontinuable_transfers_suppress_progress_and_quiet_share_stop_avoids_attention() {
    let user_paused = sample_transfer(ReceiveTransferState::Paused, None);
    assert_eq!(user_paused.progress_fraction(), Some(0.5));
    assert!(user_paused.shows_row_progress_bar());

    // Quietly auto-retired ShareStopped transfers (0 or >0 published files) never
    // render a progress bar or 0% fraction, and never raise sidebar/dock alerts.
    let mut quiet_failed = sample_transfer(ReceiveTransferState::Failed, None);
    quiet_failed.continuation = ReceiveContinuation::ShareStopped;
    quiet_failed.completed_bytes = 0;
    quiet_failed.can_discard = false;
    quiet_failed.can_dismiss = true;
    assert_eq!(quiet_failed.progress_fraction(), None);
    assert!(!quiet_failed.shows_row_progress_bar());
    assert!(quiet_failed.is_quietly_share_stopped());
    assert!(!quiet_failed.needs_attention());

    let mut quiet_partial = quiet_failed.clone();
    quiet_partial.state = ReceiveTransferState::Partial;
    quiet_partial.published_files = 4;
    quiet_partial.published_bytes = 400;
    quiet_partial.completed_bytes = 400;
    assert_eq!(quiet_partial.progress_fraction(), None);
    assert!(!quiet_partial.shows_row_progress_bar());
    assert!(quiet_partial.is_quietly_share_stopped());
    assert!(!quiet_partial.needs_attention());

    // Active-interrupted, local-error, cleanup-error, cleanup-pending,
    // unretired-inspection, or source-drift ShareStopped records still demand user attention.
    let mut active_stopped = quiet_failed.clone();
    active_stopped.error = Some(Failure::new("receive_failed", "share stopped"));
    assert!(!active_stopped.is_quietly_share_stopped());
    assert!(active_stopped.needs_attention());

    let mut cleanup_err_stopped = quiet_failed.clone();
    cleanup_err_stopped.cleanup_error = Some(Failure::new("receive_cleanup_failed", "timed out"));
    assert!(!cleanup_err_stopped.is_quietly_share_stopped());
    assert!(cleanup_err_stopped.needs_attention());
    assert!(cleanup_err_stopped.has_details());

    let mut cleanup_stopped = quiet_failed.clone();
    cleanup_stopped.attention = ReceiveTransfer::ATTENTION_CLEANUP_PENDING.into();
    cleanup_stopped.can_discard = true;
    assert!(cleanup_stopped.needs_attention());

    let mut inspected_stopped = quiet_failed;
    inspected_stopped.can_discard = true;
    assert!(inspected_stopped.needs_attention());

    let mut drift_stopped = quiet_partial;
    drift_stopped.has_source_drift = true;
    assert!(drift_stopped.needs_attention());

    // Defensive check: even a Paused + SourceChanged/ShareStopped snapshot hides bars/percentages.
    let mut defensive_paused = sample_transfer(ReceiveTransferState::Paused, None);
    defensive_paused.continuation = ReceiveContinuation::SourceChanged;
    assert_eq!(defensive_paused.progress_fraction(), None);
    assert!(!defensive_paused.shows_row_progress_bar());

    // Completed transfers always report 100%.
    let mut done = sample_transfer(ReceiveTransferState::Completed, None);
    done.continuation = ReceiveContinuation::ShareStopped;
    assert_eq!(done.progress_fraction(), Some(1.0));
}

fn sample_session(state: ReceiveSessionState) -> ReceiveSession {
    ReceiveSession {
        session_id: "rs:1".into(),
        state,
        share_id: "share".into(),
        connectivity: None,
        share_instance: "inst-1".into(),
        synthetic_root: "root".into(),
        content_path: None,
        breadcrumbs: vec![ReceiveBreadcrumb {
            directory_id: "photos".into(),
            name: "Photos".into(),
        }],
        current_directory: "photos".into(),
        page_index: 0,
        page_count: 0,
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

#[test]
fn root_permanently_unavailable_scopes_refresh_without_blocking_healthy_parent() {
    let mut source_changed = Failure::new("browse_failed", "stale");
    source_changed.engine_code = Some("source_changed".into());
    let stale_err = ReceivePageError::new(source_changed, false);
    assert!(stale_err.is_source_changed());

    // Single-folder share whose auto-entered root folder is stale: root is permanently unavailable.
    let mut stale_root = sample_session(ReceiveSessionState::Connected);
    stale_root.page_error = Some(stale_err.clone());
    assert!(stale_root.is_root_permanently_unavailable());
    assert!(!stale_root.can_refresh_page());

    // Retryable root failure still allows refresh and retry.
    let mut retryable_root = sample_session(ReceiveSessionState::Connected);
    retryable_root.page_error = Some(ReceivePageError::new(
        Failure::new("browse_failed", "timeout"),
        true,
    ));
    assert!(!retryable_root.is_root_permanently_unavailable());
    assert!(retryable_root.can_refresh_page());

    // Parent directory loaded with healthy siblings + failed stale subfolder: parent stays usable.
    let mut healthy_parent = sample_session(ReceiveSessionState::Connected);
    healthy_parent.entries.push(ReceiveEntry {
        kind: ReceiveEntryKind::File,
        node_id: "f1".into(),
        name: "readme.txt".into(),
        canonical_path: "readme.txt".into(),
        size: Some(12),
        modified_at_ms: None,
    });
    healthy_parent.page_error = Some(stale_err.clone());
    assert!(!healthy_parent.is_root_permanently_unavailable());
    assert!(healthy_parent.can_refresh_page());

    // Empty subdirectory failure still has a parent breadcrumb to return to.
    let mut empty_subdir = sample_session(ReceiveSessionState::Connected);
    empty_subdir.breadcrumbs.push(ReceiveBreadcrumb {
        directory_id: "sub".into(),
        name: "sub".into(),
    });
    empty_subdir.page_error = Some(stale_err);
    assert!(!empty_subdir.is_root_permanently_unavailable());
    assert!(empty_subdir.can_refresh_page());
}

#[test]
fn receive_session_deserializes_structured_page_error() {
    let raw = r#"{
        "session_id": "rs:1",
        "state": "connected",
        "page_index": 0,
        "page_count": 0,
        "page_error": {
            "failure": {
                "code": "browse_failed",
                "message": "catalog directory stale",
                "engine_code": "source_changed"
            },
            "retryable": false
        }
    }"#;
    let session: ReceiveSession = serde_json::from_str(raw).expect("valid receive session json");
    let page_error = session.page_error.as_ref().expect("page_error present");
    assert!(!page_error.retryable);
    assert!(page_error.is_source_changed());
    assert_eq!(page_error.failure.code, "browse_failed");
    assert!(session.is_root_permanently_unavailable());
    assert!(!session.can_refresh_page());
}

#[test]
fn single_file_source_changed_deserializes_and_disables_session_download() {
    let raw = r#"{
        "session_id": "rs:2",
        "state": "connected",
        "root_loaded": true,
        "single_file": {
            "kind": "file",
            "node_id": "f1",
            "name": "photo.png",
            "canonical_path": "photo.png",
            "size": 1024
        },
        "single_file_source_changed": true
    }"#;
    let session: ReceiveSession = serde_json::from_str(raw).expect("valid receive session json");
    assert!(session.single_file_source_changed);
    assert!(!session.can_download());
    assert!(session.can_browse());

    let healthy = sample_session(ReceiveSessionState::Connected);
    assert!(!healthy.single_file_source_changed);
    assert!(healthy.can_download());
}

#[test]
fn cleanup_error_deserializes_orthogonally_and_drives_fault_predicates() {
    let raw = r#"{
        "operation_id": "rx-clean",
        "name": "archive.tar",
        "destination_root": "C:/Downloads",
        "state": "failed",
        "cleanup_error": {
            "code": "receive_cleanup_failed",
            "message": "context deadline exceeded",
            "engine_code": "deadline"
        }
    }"#;
    let transfer: ReceiveTransfer =
        serde_json::from_str(raw).expect("valid receive transfer with cleanup_error");
    assert!(transfer.error.is_none());
    let cleanup = transfer
        .cleanup_error
        .as_ref()
        .expect("cleanup_error present");
    assert_eq!(cleanup.code, "receive_cleanup_failed");
    assert_eq!(cleanup.engine_code.as_deref(), Some("deadline"));
    assert!(transfer.has_error());
    assert!(transfer.needs_attention());
    assert!(transfer.has_details());

    // Omitting cleanup_error defaults cleanly to None for high-frequency snapshots.
    let raw_without = r#"{
        "operation_id": "rx-clean-2",
        "name": "archive.tar",
        "destination_root": "C:/Downloads",
        "state": "paused"
    }"#;
    let paused: ReceiveTransfer =
        serde_json::from_str(raw_without).expect("valid receive transfer without cleanup_error");
    assert!(paused.cleanup_error.is_none());
    assert!(!paused.is_fault_paused());
    assert!(!paused.needs_attention());
    assert!(!paused.has_details());

    // A defensive Paused snapshot carrying only cleanup_error still surfaces as a fault pause.
    let mut cleanup_paused = paused;
    cleanup_paused.cleanup_error = Some(Failure::new("receive_cleanup_failed", "io error"));
    assert!(cleanup_paused.is_fault_paused());
    assert!(cleanup_paused.needs_attention());
    assert!(cleanup_paused.has_details());

    // Local inspection disables both resume and redownload via host gating/attention,
    // while runtime teardown failures keep Retry/Resume enabled when host sets can_resume.
    let mut inspected = sample_transfer(ReceiveTransferState::Failed, None);
    inspected.attention = "needs_attention".into();
    inspected.can_resume = false;
    inspected.can_redownload = false;
    inspected.cleanup_error = Some(Failure::new("receive_cleanup_failed", "authority close"));
    assert_eq!(inspected.recovery_intent(), ReceiveRecoveryIntent::None);

    let mut runtime_teardown = sample_transfer(ReceiveTransferState::Failed, None);
    runtime_teardown.can_resume = true;
    runtime_teardown.can_redownload = true;
    runtime_teardown.cleanup_error = Some(Failure::new("receive_teardown_failed", "socket close"));
    assert_eq!(
        runtime_teardown.recovery_intent(),
        ReceiveRecoveryIntent::Retry
    );
}
