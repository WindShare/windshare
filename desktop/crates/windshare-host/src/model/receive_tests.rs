use super::{
    ReceiveBreadcrumb, ReceiveCheckpointProgress, ReceiveCleanupScope, ReceiveContinuation,
    ReceiveEntry, ReceiveEntryKind, ReceiveItemFailure, ReceivePageError, ReceiveRecoveryIntent,
    ReceiveSession, ReceiveSessionState, ReceiveTransfer, ReceiveTransferKind,
    ReceiveTransferState,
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
        attempt: 1,
        started_attempt: 1,
        created_at_ms: 0,
        state,
        content_path: None,
        discovered_files: 1,
        discovered_bytes: 1_000,
        published_files: 0,
        published_bytes: 0,
        completed_bytes: 500,
        pending_resume_bytes: 0,
        restart_reusable_bytes: 500,
        unverified_bytes: 0,
        checkpoint_progress: ReceiveCheckpointProgress::Present,
        discard_prompt: None,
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
        cleanup_scope: None,
        item_failures: Vec::new(),
        omitted_item_failures: 0,
        conflict_pages: None,
        name_adjustments_count: 0,
    }
}

#[test]
fn pending_history_is_display_only_until_reconciled() {
    let mut transfer = sample_transfer(ReceiveTransferState::Downloading, None);
    transfer.pending_resume_bytes = 300;
    assert_eq!(transfer.display_bytes(), 800);
    assert_eq!(transfer.remaining_transfer_bytes(), None);

    // A valid prefix replaces its hint, while the rest may be withdrawn.
    transfer.completed_bytes += 200;
    transfer.pending_resume_bytes -= 200;
    assert_eq!(transfer.display_bytes(), 800);
    assert_eq!(transfer.remaining_transfer_bytes(), None);
    transfer.pending_resume_bytes = 0;
    assert_eq!(transfer.display_bytes(), 700);
    assert_eq!(transfer.remaining_transfer_bytes(), Some(300));
    transfer.counters_exact = false;
    assert_eq!(transfer.remaining_transfer_bytes(), None);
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
            connection_problem: None,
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
    assert!(paused_dir.should_confirm_discard());

    // Cross-restart retained transfer waiting to reopen the original link is still resumable.
    let mut reopen_needed = paused_dir.clone();
    reopen_needed.retained = true;
    reopen_needed.continuation = ReceiveContinuation::ReopenNeeded;
    assert!(reopen_needed.should_confirm_discard());

    // Non-cleanup needs_attention transfer keeps confirmation so users can inspect before discarding,
    // while still disabling resume/redownload recovery actions.
    let mut attention = paused_dir.clone();
    attention.state = ReceiveTransferState::Failed;
    attention.attention = "destination-ownership-unknown".into();
    assert!(!attention.is_cleanup_pending());
    assert!(attention.should_confirm_discard());
    assert_eq!(attention.recovery_intent(), ReceiveRecoveryIntent::None);

    // Mid-cleanup transfers have already started retirement: allow one-click Retry cleanup without
    // re-prompting about partial progress loss, and disable all recovery actions.
    let mut cleanup_pending = paused_dir.clone();
    cleanup_pending.state = ReceiveTransferState::Failed;
    cleanup_pending.attention = ReceiveTransfer::ATTENTION_CLEANUP_PENDING.into();
    assert!(cleanup_pending.is_cleanup_pending());
    assert!(!cleanup_pending.should_confirm_discard());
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
    assert!(!source_changed.should_confirm_discard());

    // ShareStopped holds no reusable progress even when historical bytes were recorded.
    let mut share_stopped = paused_dir;
    share_stopped.state = ReceiveTransferState::Failed;
    share_stopped.continuation = ReceiveContinuation::ShareStopped;
    share_stopped.can_resume = false;
    share_stopped.can_redownload = false;
    assert!(!share_stopped.should_confirm_discard());
}

#[test]
fn redownload_confirmation_protects_reusable_progress_including_mixed_conflicts() {
    // Pure in-memory inspection (e.g. Authority.Close failed before disk scan verifies health):
    // RestartReusableBytes is zeroed while completed_bytes still reflects staged disk progress.
    let mut mem_inspected = sample_transfer(ReceiveTransferState::Failed, None);
    mem_inspected.can_resume = false;
    mem_inspected.can_redownload = true;
    mem_inspected.can_discard = true;
    mem_inspected.restart_reusable_bytes = 0;
    mem_inspected.completed_bytes = 40_000_000_000;
    assert!(mem_inspected.should_confirm_discard());

    // Mixed source drift with reusable progress confirms before wiping progress on secondary Redownload.
    let mut mixed_drift = sample_transfer(ReceiveTransferState::Partial, None);
    mixed_drift.has_source_drift = true;
    mixed_drift.can_resume = true;
    mixed_drift.can_redownload = true;
    mixed_drift.can_discard = true;
    assert_eq!(
        mixed_drift.recovery_intent(),
        ReceiveRecoveryIntent::RetryOrRedownload
    );
    assert!(mixed_drift.should_confirm_discard());

    // Mixed checkpoint conflict: one conflicted file alongside sibling files with
    // reusable staged .part data must confirm before discarding the entire task,
    // while presenting the non-destructive retry first.
    for code in [
        "checkpoint_revision_conflict",
        "checkpoint_invalid",
        "checkpoint_failed",
    ] {
        let mut err = Failure::new("receive_failed", code);
        err.engine_code = Some(code.into());
        let mut mixed_staged = sample_transfer(ReceiveTransferState::Partial, Some(err));
        mixed_staged.kind = ReceiveTransferKind::Directory;
        mixed_staged.can_resume = true;
        mixed_staged.can_redownload = true;
        mixed_staged.can_discard = true;
        mixed_staged.restart_reusable_bytes = 40_000_000_000;
        mixed_staged.completed_bytes = 40_000_000_000;
        assert_eq!(
            mixed_staged.recovery_intent(),
            if code == "checkpoint_failed" {
                ReceiveRecoveryIntent::Retry
            } else {
                ReceiveRecoveryIntent::RetryOrRedownload
            }
        );
        assert!(
            mixed_staged.should_confirm_discard(),
            "mixed checkpoint conflict {code} with reusable staged data must confirm"
        );
    }

    // Mixed checkpoint conflict via item_failures with published files (delivery
    // manifest, zero staged bytes) also confirms consistently with Discard.
    for kind in ["revision-conflict", "checkpoint-invalid"] {
        let mut mixed_manifest = sample_transfer(ReceiveTransferState::Partial, None);
        mixed_manifest.kind = ReceiveTransferKind::Directory;
        mixed_manifest.can_resume = true;
        mixed_manifest.can_redownload = true;
        mixed_manifest.can_discard = true;
        mixed_manifest.published_files = 50;
        mixed_manifest.published_bytes = 50_000;
        mixed_manifest.completed_bytes = 50_000;
        mixed_manifest.restart_reusable_bytes = 0;
        mixed_manifest.item_failures.push(ReceiveItemFailure {
            path: "changed.bin".into(),
            kind: kind.into(),
            review_target: None,
            concurrent_destination: None,
            restart_id: None,
        });
        assert_eq!(
            mixed_manifest.recovery_intent(),
            ReceiveRecoveryIntent::RetryOrRedownload
        );
        assert!(
            mixed_manifest.should_confirm_discard(),
            "mixed item conflict {kind} with delivery manifest must confirm"
        );
    }

    // Purely conflicted checkpoints (conflicted files withdraw reusable/completed bytes)
    // and missing retained outputs stay one-click.
    for code in [
        "checkpoint_revision_conflict",
        "checkpoint_invalid",
        "checkpoint_failed",
        "retained_output_missing",
    ] {
        let mut err = Failure::new("receive_failed", code);
        err.engine_code = Some(code.into());
        let mut conflicted = sample_transfer(ReceiveTransferState::Failed, Some(err));
        conflicted.can_resume = false;
        conflicted.can_redownload = true;
        conflicted.can_discard = code != "retained_output_missing";
        conflicted.completed_bytes = 0;
        conflicted.restart_reusable_bytes = 0;
        conflicted.published_files = 0;
        conflicted.checkpoint_progress = ReceiveCheckpointProgress::Empty;
        assert!(
            !conflicted.should_confirm_discard(),
            "pure checkpoint conflict {code} with zero reusable data should remain one-click"
        );
    }
}

#[test]
fn discard_confirmation_requires_positive_evidence_of_empty_progress() {
    let mut raw = serde_json::json!({
        "operation_id": "row",
        "receive_operation_id": "a1",
        "name": "archive.tar",
        "destination_root": "C:/Downloads",
        "state": "paused",
        "can_discard": true,
        "can_redownload": true,
        "completed_bytes": 0,
    });
    let confirm = |row: &serde_json::Value| {
        serde_json::from_value::<ReceiveTransfer>(row.clone())
            .expect("valid transfer")
            .should_confirm_discard()
    };
    assert!(confirm(&raw));
    raw["checkpoint_progress"] = "unknown".into();
    assert!(confirm(&raw));
    raw["checkpoint_progress"] = "empty".into();
    assert!(!confirm(&raw));
    raw["checkpoint_progress"] = "present".into();
    raw["unverified_bytes"] = 500.into();
    assert!(confirm(&raw));
    raw["attention"] = ReceiveTransfer::ATTENTION_CLEANUP_PENDING.into();
    assert!(!confirm(&raw));

    let mut no_checkpoint = sample_transfer(ReceiveTransferState::Failed, None);
    no_checkpoint.can_discard = false;
    assert!(!no_checkpoint.should_confirm_discard());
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

    // Active-interrupted, local-error, output/unclassified cleanup-error,
    // cleanup-pending, unretired-inspection, or source-drift ShareStopped
    // records still demand user attention.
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

#[test]
fn quiet_share_stop_ignores_runtime_teardown_while_gating_blocking_errors() {
    let mut quiet_failed_runtime = sample_transfer(ReceiveTransferState::Failed, None);
    quiet_failed_runtime.continuation = ReceiveContinuation::ShareStopped;
    quiet_failed_runtime.completed_bytes = 0;
    quiet_failed_runtime.can_discard = false;
    quiet_failed_runtime.can_dismiss = true;
    quiet_failed_runtime.cleanup_error =
        Some(Failure::new("receive_teardown_failed", "socket close"));
    quiet_failed_runtime.cleanup_scope = Some(ReceiveCleanupScope::Runtime);
    assert!(!quiet_failed_runtime.has_blocking_error());
    assert!(quiet_failed_runtime.is_quietly_share_stopped());
    assert!(!quiet_failed_runtime.needs_attention());
    assert!(quiet_failed_runtime.has_details());

    let mut quiet_partial_runtime = quiet_failed_runtime.clone();
    quiet_partial_runtime.state = ReceiveTransferState::Partial;
    quiet_partial_runtime.published_files = 4;
    quiet_partial_runtime.published_bytes = 400;
    quiet_partial_runtime.completed_bytes = 400;
    assert!(!quiet_partial_runtime.has_blocking_error());
    assert!(quiet_partial_runtime.is_quietly_share_stopped());
    assert!(!quiet_partial_runtime.needs_attention());
    assert!(quiet_partial_runtime.has_details());

    // Primary error alongside a runtime teardown note still demands attention.
    let mut active_stopped = quiet_failed_runtime.clone();
    active_stopped.error = Some(Failure::new("receive_failed", "share stopped"));
    assert!(active_stopped.has_blocking_error());
    assert!(!active_stopped.is_quietly_share_stopped());
    assert!(active_stopped.needs_attention());

    // Explicit output cleanup failure and unclassified cleanup failure (fail-closed)
    // both remain blocking errors that raise attention.
    let mut output_cleanup = quiet_failed_runtime.clone();
    output_cleanup.cleanup_scope = Some(ReceiveCleanupScope::Output);
    assert!(output_cleanup.has_blocking_error());
    assert!(!output_cleanup.is_quietly_share_stopped());
    assert!(output_cleanup.needs_attention());

    let mut unclassified_cleanup = quiet_failed_runtime;
    unclassified_cleanup.cleanup_scope = None;
    assert!(unclassified_cleanup.has_blocking_error());
    assert!(!unclassified_cleanup.is_quietly_share_stopped());
    assert!(unclassified_cleanup.needs_attention());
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
fn cleanup_error_deserializes_orthogonally_and_fails_closed_without_scope() {
    let raw = r#"{
        "operation_id": "rx-clean",
        "name": "archive.tar",
        "destination_root": "C:/Downloads",
        "state": "failed",
        "cleanup_error": {
            "code": "receive_cleanup_failed",
            "message": "context deadline exceeded",
            "engine_code": "deadline"
        },
        "cleanup_scope": "output"
    }"#;
    let transfer: ReceiveTransfer =
        serde_json::from_str(raw).expect("valid receive transfer with output cleanup_error");
    assert!(transfer.error.is_none());
    let (cleanup, scope) = transfer.cleanup_failure().expect("cleanup_failure present");
    assert_eq!(scope, ReceiveCleanupScope::Output);
    assert_eq!(cleanup.code, "receive_cleanup_failed");
    assert_eq!(cleanup.engine_code.as_deref(), Some("deadline"));
    assert!(transfer.has_blocking_error());
    assert!(transfer.has_output_cleanup_error());
    assert!(transfer.needs_attention());
    assert!(transfer.has_details());

    // Unclassified cleanup errors (omitted cleanup_scope) fail closed as Output.
    let raw_unclassified = r#"{
        "operation_id": "rx-clean-unclassified",
        "name": "archive.tar",
        "destination_root": "C:/Downloads",
        "state": "paused",
        "cleanup_error": {
            "code": "receive_cleanup_failed",
            "message": "io error"
        }
    }"#;
    let unclassified: ReceiveTransfer = serde_json::from_str(raw_unclassified)
        .expect("valid receive transfer with omitted cleanup_scope");
    assert_eq!(unclassified.cleanup_scope, None);
    assert_eq!(
        unclassified.cleanup_failure().map(|(_, s)| s),
        Some(ReceiveCleanupScope::Output)
    );
    assert!(unclassified.has_output_cleanup_error());
    assert!(unclassified.is_fault_paused());
    assert!(unclassified.needs_attention());
    assert!(unclassified.has_details());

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
    assert!(paused.cleanup_scope.is_none());
    assert!(paused.cleanup_failure().is_none());
    assert!(!paused.is_fault_paused());
    assert!(!paused.needs_attention());
    assert!(!paused.has_details());
}

#[test]
fn runtime_cleanup_scope_preserves_completed_and_paused_while_output_inspection_gates_recovery() {
    // Completed transfer with runtime teardown failure stays Completed without
    // raising attention badges, keeps Open folder and Dismiss, and remains expandable.
    let raw_completed_runtime = r#"{
        "operation_id": "rx-done-runtime",
        "name": "archive.tar",
        "destination_root": "C:/Downloads",
        "state": "completed",
        "can_dismiss": true,
        "cleanup_error": {
            "code": "receive_teardown_failed",
            "message": "socket close failed"
        },
        "cleanup_scope": "runtime"
    }"#;
    let completed_runtime: ReceiveTransfer = serde_json::from_str(raw_completed_runtime)
        .expect("valid completed transfer with runtime cleanup_error");
    assert_eq!(
        completed_runtime.cleanup_failure().map(|(_, s)| s),
        Some(ReceiveCleanupScope::Runtime)
    );
    assert!(!completed_runtime.has_blocking_error());
    assert!(!completed_runtime.has_output_cleanup_error());
    assert!(!completed_runtime.is_fault_paused());
    assert!(!completed_runtime.needs_attention());
    assert!(completed_runtime.has_details());
    assert!(completed_runtime.can_reveal_output());
    assert!(completed_runtime.is_clearable_completed());
    assert_eq!(
        completed_runtime.recovery_intent(),
        ReceiveRecoveryIntent::None
    );

    // User-paused transfer with runtime teardown failure stays a normal resumable
    // pause (not fault-paused, no attention alert) while retaining details.
    let raw_paused_runtime = r#"{
        "operation_id": "rx-paused-runtime",
        "name": "archive.tar",
        "destination_root": "C:/Downloads",
        "state": "paused",
        "can_resume": true,
        "can_redownload": true,
        "cleanup_error": {
            "code": "receive_teardown_failed",
            "message": "socket close failed"
        },
        "cleanup_scope": "runtime"
    }"#;
    let paused_runtime: ReceiveTransfer = serde_json::from_str(raw_paused_runtime)
        .expect("valid paused transfer with runtime cleanup_error");
    assert!(!paused_runtime.has_blocking_error());
    assert!(!paused_runtime.has_output_cleanup_error());
    assert!(!paused_runtime.is_fault_paused());
    assert!(!paused_runtime.needs_attention());
    assert!(paused_runtime.has_details());
    assert!(paused_runtime.shows_row_progress_bar());
    assert_eq!(
        paused_runtime.recovery_intent(),
        ReceiveRecoveryIntent::Resume
    );

    // Pure in-memory inspection (empty attention, owned checkpoint) keeps discard-first
    // Redownload while persistent disk attention disables both Resume and Redownload.
    let mut mem_inspected = sample_transfer(ReceiveTransferState::Failed, None);
    mem_inspected.can_resume = false;
    mem_inspected.can_redownload = true;
    mem_inspected.cleanup_error = Some(Failure::new("receive_cleanup_failed", "authority close"));
    mem_inspected.cleanup_scope = Some(ReceiveCleanupScope::Output);
    assert!(mem_inspected.has_output_cleanup_error());
    assert!(mem_inspected.needs_attention());
    assert_eq!(
        mem_inspected.recovery_intent(),
        ReceiveRecoveryIntent::Redownload
    );

    let mut disk_attention = mem_inspected;
    disk_attention.attention = "needs_attention".into();
    disk_attention.can_redownload = false;
    assert_eq!(
        disk_attention.recovery_intent(),
        ReceiveRecoveryIntent::None
    );

    let mut runtime_teardown = sample_transfer(ReceiveTransferState::Failed, None);
    runtime_teardown.can_resume = true;
    runtime_teardown.can_redownload = true;
    runtime_teardown.cleanup_error = Some(Failure::new("receive_teardown_failed", "socket close"));
    runtime_teardown.cleanup_scope = Some(ReceiveCleanupScope::Runtime);
    assert!(!runtime_teardown.has_output_cleanup_error());
    assert!(runtime_teardown.needs_attention());
    assert_eq!(
        runtime_teardown.recovery_intent(),
        ReceiveRecoveryIntent::Retry
    );
}

#[test]
fn breadcrumb_display_fallback_preserves_whitespace_canonical_path() {
    let mut session = sample_session(ReceiveSessionState::Connected);
    session.breadcrumbs = vec![
        ReceiveBreadcrumb {
            directory_id: "0102030405060708".into(),
            name: String::new(),
        },
        ReceiveBreadcrumb {
            directory_id: "deadbeef11223344".into(),
            name: "   ".into(),
        },
        ReceiveBreadcrumb {
            directory_id: "cafebabe55667788".into(),
            name: "\u{3000}".into(),
        },
    ];

    assert_eq!(session.breadcrumbs[0].display_name(), None);
    assert_eq!(session.breadcrumbs[1].display_name(), Some("deadbeef"));
    assert_eq!(session.breadcrumbs[2].display_name(), Some("cafebabe"));
    assert_eq!(session.current_directory_display_name(), Some("cafebabe"));
    assert_eq!(
        session.current_canonical_path().as_deref(),
        Some("   /\u{3000}")
    );

    // Non-blank names with leading/trailing spaces keep their exact spelling in both display and path.
    session.breadcrumbs.push(ReceiveBreadcrumb {
        directory_id: "9988776655443322".into(),
        name: " Photos ".into(),
    });
    assert_eq!(session.current_directory_display_name(), Some(" Photos "));
    assert_eq!(
        session.current_canonical_path().as_deref(),
        Some("   /\u{3000}/ Photos ")
    );

    // Whitespace-only breadcrumb without a directory_id degrades safely to None.
    let no_id = ReceiveBreadcrumb {
        directory_id: String::new(),
        name: " ".into(),
    };
    assert_eq!(no_id.display_name(), None);
}

#[test]
fn discard_prompt_preserves_the_refused_request_and_action() {
    for (command, expected) in [
        (
            "receive_discard",
            super::DiscardPrompt::Clear {
                request_id: "12".into(),
            },
        ),
        (
            "receive_redownload",
            super::DiscardPrompt::Redownload {
                request_id: "12".into(),
            },
        ),
    ] {
        let prompt: super::DiscardPrompt = serde_json::from_value(serde_json::json!({
            "command": command, "request_id": "12"
        }))
        .unwrap();
        assert_eq!(prompt, expected);
    }
}
