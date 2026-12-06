use super::{ReceiveRecoveryIntent, ReceiveTransfer, ReceiveTransferKind, ReceiveTransferState};
use crate::Failure;

fn sample_transfer(state: ReceiveTransferState, error: Option<Failure>) -> ReceiveTransfer {
    ReceiveTransfer {
        operation_id: "rx-1".into(),
        receive_operation_id: String::new(),
        session_id: "sess-1".into(),
        share_instance: "inst-1".into(),
        retained: false,
        needs_link: false,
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
        share_stopped: false,
        has_source_drift: false,
        needs_new_link: false,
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
