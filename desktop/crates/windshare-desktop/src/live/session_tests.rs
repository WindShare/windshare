use super::{RuntimeNotice, reconciled_blocked_toast, select_runtime_notice};
use crate::localization::{Language, Text};
use windshare_host::{
    ConfigAccessOp, ConfigFailure, ConfigFailureKind, ConfigPathOrigin, Connection, Failure, Model,
    ReceiveContinuation, ReceiveTransfer, ReceiveTransferKind, ReceiveTransferState,
};

fn empty_env_config() -> ConfigFailure {
    ConfigFailure {
        operation: ConfigAccessOp::Load,
        kind: ConfigFailureKind::EmptyEnvPath,
        origin: ConfigPathOrigin::Environment,
        path: None,
        field: None,
        member: None,
        reason: None,
        reason_arg: None,
    }
}

fn failure_with(config: ConfigFailure) -> Failure {
    Failure {
        code: "settings_unavailable".into(),
        message: "raw".into(),
        engine_code: None,
        destination_binding: None,
        retry_after_ms: None,
        source_path: None,
        source_invalid_name: None,
        selection_collision: None,
        config_failure: Some(Box::new(config)),
    }
}

#[test]
fn select_runtime_notice_suppresses_only_matching_config_failure() {
    let empty_env = empty_env_config();
    let command_error = failure_with(empty_env.clone());

    assert_eq!(
        select_runtime_notice(
            None,
            Some(&command_error),
            &Connection::Connected,
            Some(&empty_env),
            Language::English,
        ),
        None
    );

    assert!(
        select_runtime_notice(
            None,
            Some(&command_error),
            &Connection::Connected,
            None,
            Language::English,
        )
        .is_some()
    );

    let other_config = ConfigFailure {
        kind: ConfigFailureKind::NotFound,
        path: Some("/tmp/missing.json".into()),
        ..empty_env.clone()
    };
    assert!(
        select_runtime_notice(
            None,
            Some(&command_error),
            &Connection::Connected,
            Some(&other_config),
            Language::English,
        )
        .is_some()
    );

    assert_eq!(
        select_runtime_notice(
            Some("local failure"),
            Some(&command_error),
            &Connection::Connected,
            Some(&empty_env),
            Language::English,
        ),
        Some(RuntimeNotice {
            message: "local failure".into(),
            dismissible: true,
        })
    );

    assert_eq!(
        select_runtime_notice(
            None,
            Some(&command_error),
            &Connection::Closed(Err("host closed".into())),
            Some(&empty_env),
            Language::English,
        ),
        Some(RuntimeNotice {
            message: "host closed".into(),
            dismissible: false,
        })
    );
}

fn sample_receive(
    operation_id: &str,
    state: ReceiveTransferState,
    retained: bool,
) -> ReceiveTransfer {
    ReceiveTransfer {
        operation_id: operation_id.into(),
        receive_operation_id: String::new(),
        session_id: String::new(),
        share_instance: "share-a".into(),
        retained,
        continuation: ReceiveContinuation::Ready,
        external_running: false,
        attention: String::new(),
        name: "photos".into(),
        kind: ReceiveTransferKind::Directory,
        target_path: String::new(),
        destination: String::new(),
        destination_root: "/downloads".into(),
        destination_adjusted: false,
        created_at_ms: 0,
        state,
        content_path: None,
        discovered_files: 0,
        discovered_bytes: 0,
        published_files: 0,
        published_bytes: 0,
        completed_bytes: 0,
        restart_reusable_bytes: 0,
        bytes_per_second: 0,
        discovery_complete: false,
        counters_exact: false,
        source_omitted_entries: 0,
        has_source_drift: false,
        can_pause: false,
        can_resume: false,
        can_redownload: false,
        can_discard: false,
        can_dismiss: false,
        error: None,
        item_failures: Vec::new(),
        omitted_item_failures: 0,
        name_adjustments_count: 0,
    }
}

#[test]
fn reconciled_blocked_toast_surfaces_only_active_reconciliations() {
    let mut prev = Model {
        session_id: Some("sess-1".into()),
        receives: vec![sample_receive(
            "dl-1",
            ReceiveTransferState::Preparing,
            false,
        )],
        ..Model::default()
    };
    let mut ret_attn = sample_receive("retained:aa", ReceiveTransferState::Failed, true);
    ret_attn.attention = "cleanup_pending".into();
    let curr_attn = Model {
        session_id: Some("sess-1".into()),
        receives: vec![ret_attn],
        ..Model::default()
    };
    assert!(matches!(
        reconciled_blocked_toast(&prev, &curr_attn),
        Some(Text::DownloadFailedToast)
    ));

    let mut ret_running = sample_receive("retained:bb", ReceiveTransferState::Downloading, true);
    ret_running.external_running = true;
    let curr_running = Model {
        session_id: Some("sess-1".into()),
        receives: vec![ret_running],
        ..Model::default()
    };
    assert!(matches!(
        reconciled_blocked_toast(&prev, &curr_running),
        Some(Text::RunningElsewhere)
    ));

    // Dismissing an already-settled Failed transfer must NOT fire a spurious toast.
    prev.receives[0].state = ReceiveTransferState::Failed;
    assert!(reconciled_blocked_toast(&prev, &curr_attn).is_none());

    // Host reconnect (session_id change) must NOT fire a toast.
    prev.receives[0].state = ReceiveTransferState::Preparing;
    let mut reconnected = curr_attn;
    reconnected.session_id = Some("sess-2".into());
    assert!(reconciled_blocked_toast(&prev, &reconnected).is_none());
}
