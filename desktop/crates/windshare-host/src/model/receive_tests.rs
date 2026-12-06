use super::{
    ReceiveContinuation, ReceiveRecoveryIntent, ReceiveTransfer, ReceiveTransferKind,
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

    // Non-exhausted needs_attention transfer keeps confirmation so users can inspect before discarding.
    let mut attention = paused_dir.clone();
    attention.state = ReceiveTransferState::Failed;
    attention.attention = "destination-ownership-unknown".into();
    assert!(attention.has_reusable_progress());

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
