use super::select_share_transfer_dock;
use windshare_host::{
    Model, ReceiveSession, ReceiveSessionState, ReceiveTransfer, ReceiveTransferKind,
    ReceiveTransferState,
};

fn session(share_instance: &str) -> ReceiveSession {
    ReceiveSession {
        session_id: "sess-1".into(),
        state: ReceiveSessionState::Connected,
        share_id: "share-1".into(),
        connectivity: None,
        share_instance: share_instance.into(),
        synthetic_root: "root".into(),
        content_path: None,
        breadcrumbs: Vec::new(),
        current_directory: "root".into(),
        page_index: 0,
        has_more: false,
        loading_page: false,
        root_loaded: true,
        loading_directory_name: String::new(),
        scan_discovered_entries: None,
        omitted_count: 0,
        entries: Vec::new(),
        single_file: None,
        page_error: None,
        error: None,
    }
}

fn transfer(
    op_id: &str,
    share_instance: &str,
    state: ReceiveTransferState,
    retained: bool,
) -> ReceiveTransfer {
    ReceiveTransfer {
        operation_id: op_id.into(),
        receive_operation_id: String::new(),
        session_id: "sess-1".into(),
        share_instance: share_instance.into(),
        retained,
        needs_link: false,
        external_running: false,
        attention: String::new(),
        name: format!("{op_id}.bin"),
        kind: ReceiveTransferKind::File,
        destination: String::new(),
        destination_root: "/tmp".into(),
        destination_adjusted: false,
        created_at_ms: 0,
        state,
        content_path: None,
        discovered_files: 1,
        discovered_bytes: 100,
        published_files: 0,
        published_bytes: 0,
        completed_bytes: 0,
        restart_reusable_bytes: 0,
        bytes_per_second: 0,
        discovery_complete: true,
        counters_exact: true,
        source_omitted_entries: 0,
        share_stopped: false,
        has_source_drift: false,
        can_pause: state.is_active(),
        can_resume: matches!(
            state,
            ReceiveTransferState::Paused
                | ReceiveTransferState::Failed
                | ReceiveTransferState::Partial
        ),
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
fn dock_prioritizes_active_over_failed_paused_and_completed() {
    let model = Model {
        receives: vec![
            transfer("done-1", "inst-a", ReceiveTransferState::Completed, false),
            transfer("paused-1", "inst-a", ReceiveTransferState::Paused, false),
            transfer("failed-1", "inst-a", ReceiveTransferState::Failed, false),
            transfer(
                "active-1",
                "inst-a",
                ReceiveTransferState::Downloading,
                false,
            ),
            transfer(
                "other-share",
                "inst-b",
                ReceiveTransferState::Downloading,
                false,
            ),
            transfer("retained-1", "inst-a", ReceiveTransferState::Paused, true),
            transfer(
                "cancelled-1",
                "inst-a",
                ReceiveTransferState::Cancelled,
                false,
            ),
        ],
        ..Model::default()
    };

    let dock = select_share_transfer_dock(&model, &session("inst-a"), |_| false).unwrap();
    assert_eq!(dock.primary.operation_id, "active-1");
    assert_eq!(dock.extra_count, 3);
    assert_eq!(
        dock.represented_ops,
        vec!["active-1", "failed-1", "paused-1", "done-1"]
    );
}

#[test]
fn dock_hides_dismissed_completed_transfers_but_keeps_active_ones_visible() {
    let mut model = Model {
        receives: vec![
            transfer("done-1", "inst-a", ReceiveTransferState::Completed, false),
            transfer("active-1", "inst-a", ReceiveTransferState::Preparing, false),
        ],
        ..Model::default()
    };

    let dock = select_share_transfer_dock(&model, &session("inst-a"), |op| {
        op == "done-1" || op == "active-1"
    })
    .unwrap();
    assert_eq!(dock.primary.operation_id, "active-1");
    assert_eq!(dock.extra_count, 0);

    model.receives.pop();
    assert!(select_share_transfer_dock(&model, &session("inst-a"), |op| op == "done-1").is_none());
}
