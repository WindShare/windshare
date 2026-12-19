use super::{
    CompletedScopeMatch, compact_transfer_subtitle, completed_scope_match,
    matching_resumable_transfers, select_share_transfer_dock,
};
use crate::localization::{Language, Text};
use windshare_host::{
    Failure, Model, ReceiveContinuation, ReceiveSession, ReceiveSessionState, ReceiveTransfer,
    ReceiveTransferKind, ReceiveTransferState,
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
        continuation: ReceiveContinuation::Ready,
        external_running: false,
        attention: String::new(),
        name: format!("{op_id}.bin"),
        kind: ReceiveTransferKind::File,
        target_path: String::new(),
        destination: String::new(),
        destination_root: "/tmp".into(),
        destination_adjusted: false,
        attempt: 1,
        started_attempt: 1,
        created_at_ms: 0,
        state,
        content_path: None,
        discovered_files: 1,
        discovered_bytes: 100,
        published_files: 0,
        published_bytes: 0,
        completed_bytes: 0,
        pending_resume_bytes: 0,
        restart_reusable_bytes: 0,
        unverified_bytes: 0,
        checkpoint_progress: windshare_host::ReceiveCheckpointProgress::Unknown,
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
        can_redownload: false,
        can_discard: false,
        can_dismiss: !state.is_active(),
        error: None,
        cleanup_error: None,
        cleanup_scope: None,
        item_failures: Vec::new(),
        omitted_item_failures: 0,
        conflict_pages: None,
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
    // Completed history stays represented (so it never leaks to the resume banner)
    // but only unfinished/actionable extra transfers count toward the "+N more" badge.
    assert_eq!(dock.extra_count, 2);
    assert_eq!(
        dock.represented_ops,
        vec!["active-1", "failed-1", "paused-1", "done-1"]
    );
}

#[test]
fn dock_prioritizes_fault_paused_above_user_paused() {
    let mut disk_full = transfer("paused-full", "inst-a", ReceiveTransferState::Paused, false);
    disk_full.error = Some(Failure::new("receive_failed", "output_no_space"));
    let model = Model {
        receives: vec![
            transfer("paused-user", "inst-a", ReceiveTransferState::Paused, false),
            disk_full,
        ],
        ..Model::default()
    };

    let dock = select_share_transfer_dock(&model, &session("inst-a"), |_| false).unwrap();
    assert_eq!(dock.primary.operation_id, "paused-full");
    assert_eq!(dock.represented_ops, vec!["paused-full", "paused-user"]);

    // Non-output runtime teardown failures neither promote Completed transfers above
    // Paused work nor treat user-initiated pauses as fault pauses.
    let mut done_runtime = transfer("done-rt", "inst-a", ReceiveTransferState::Completed, false);
    done_runtime.cleanup_error = Some(Failure::new("receive_teardown_failed", "socket close"));
    done_runtime.cleanup_scope = Some(windshare_host::ReceiveCleanupScope::Runtime);
    let mut paused_runtime = transfer("paused-rt", "inst-a", ReceiveTransferState::Paused, false);
    paused_runtime.cleanup_error = Some(Failure::new("receive_teardown_failed", "socket close"));
    paused_runtime.cleanup_scope = Some(windshare_host::ReceiveCleanupScope::Runtime);
    let runtime_model = Model {
        receives: vec![
            done_runtime,
            transfer("paused-user", "inst-a", ReceiveTransferState::Paused, false),
            paused_runtime,
        ],
        ..Model::default()
    };
    let runtime_dock =
        select_share_transfer_dock(&runtime_model, &session("inst-a"), |_| false).unwrap();
    assert_eq!(runtime_dock.primary.operation_id, "paused-user");
    assert_eq!(
        runtime_dock.represented_ops,
        vec!["paused-user", "paused-rt", "done-rt"]
    );

    // A cleanly retired ShareStopped transfer with a runtime teardown note must
    // stay below real output cleanup faults in the dock.
    let mut quiet_stopped_rt =
        transfer("stopped-rt", "inst-a", ReceiveTransferState::Partial, false);
    quiet_stopped_rt.continuation = windshare_host::ReceiveContinuation::ShareStopped;
    quiet_stopped_rt.can_discard = false;
    quiet_stopped_rt.can_dismiss = true;
    quiet_stopped_rt.cleanup_error = Some(Failure::new("receive_teardown_failed", "socket close"));
    quiet_stopped_rt.cleanup_scope = Some(windshare_host::ReceiveCleanupScope::Runtime);
    let mut output_fault_stopped =
        transfer("stopped-out", "inst-a", ReceiveTransferState::Failed, false);
    output_fault_stopped.continuation = windshare_host::ReceiveContinuation::ShareStopped;
    output_fault_stopped.can_discard = true;
    output_fault_stopped.cleanup_error =
        Some(Failure::new("discard_cleanup_pending", "files locked"));
    output_fault_stopped.cleanup_scope = Some(windshare_host::ReceiveCleanupScope::Output);
    let stopped_model = Model {
        receives: vec![quiet_stopped_rt, output_fault_stopped],
        ..Model::default()
    };
    let stopped_dock =
        select_share_transfer_dock(&stopped_model, &session("inst-a"), |_| false).unwrap();
    assert_eq!(stopped_dock.primary.operation_id, "stopped-out");
    assert_eq!(
        stopped_dock.represented_ops,
        vec!["stopped-out", "stopped-rt"]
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

#[test]
fn dismissing_paused_dock_item_does_not_rebound_into_resume_banner() {
    let model = Model {
        receives: vec![
            transfer("paused-1", "inst-a", ReceiveTransferState::Paused, false),
            transfer("retained-1", "inst-a", ReceiveTransferState::Paused, true),
        ],
        ..Model::default()
    };
    let s = session("inst-a");
    let dismissed = |op: &str| op == "paused-1";
    let dock = select_share_transfer_dock(&model, &s, dismissed);
    assert!(dock.is_none());

    let excluded_ops: &[&str] = dock
        .as_ref()
        .map_or(&[], |item| item.represented_ops.as_slice());
    let banner = matching_resumable_transfers(&model, &s, None, |op| {
        excluded_ops.contains(&op) || dismissed(op)
    });
    assert_eq!(banner.len(), 1);
    assert_eq!(banner[0].operation_id, "retained-1");
}

#[test]
fn guided_resume_prioritizes_requested_operation_over_larger_checkpoint() {
    let mut small = transfer("ret-small", "inst-a", ReceiveTransferState::Paused, true);
    small.completed_bytes = 500;
    let mut large = transfer("ret-large", "inst-a", ReceiveTransferState::Paused, true);
    large.completed_bytes = 9_000;
    let model = Model {
        receives: vec![large, small],
        ..Model::default()
    };

    let banner =
        matching_resumable_transfers(&model, &session("inst-a"), Some("ret-small"), |_| false);
    assert_eq!(banner[0].operation_id, "ret-small");
    assert_eq!(banner[1].operation_id, "ret-large");
}

#[test]
fn stopped_session_hides_resumable_banner() {
    let model = Model {
        receives: vec![transfer(
            "paused-1",
            "inst-a",
            ReceiveTransferState::Paused,
            false,
        )],
        ..Model::default()
    };
    let mut stopped = session("inst-a");
    stopped.state = ReceiveSessionState::Stopped;
    assert_eq!(
        matching_resumable_transfers(&model, &stopped, None, |_| false).len(),
        0
    );
}

#[test]
fn completed_scope_match_distinguishes_whole_share_subfolder_and_selection() {
    let mut whole = transfer("all-1", "inst-a", ReceiveTransferState::Completed, false);
    whole.kind = ReceiveTransferKind::Directory;
    whole.target_path = String::new();
    assert_eq!(
        completed_scope_match(&whole, None),
        CompletedScopeMatch::ExactScope
    );
    assert_eq!(
        completed_scope_match(&whole, Some("project/docs")),
        CompletedScopeMatch::WholeShare
    );

    let mut subdir = transfer("sub-1", "inst-a", ReceiveTransferState::Completed, false);
    subdir.kind = ReceiveTransferKind::Directory;
    subdir.target_path = "project/docs".into();
    assert_eq!(
        completed_scope_match(&subdir, None),
        CompletedScopeMatch::None
    );
    assert_eq!(
        completed_scope_match(&subdir, Some("project/docs")),
        CompletedScopeMatch::ExactScope
    );
    assert_eq!(
        completed_scope_match(&subdir, Some("project/other")),
        CompletedScopeMatch::None
    );

    let mut selection = transfer("sel-1", "inst-a", ReceiveTransferState::Completed, false);
    selection.kind = ReceiveTransferKind::Selection;
    selection.target_path = String::new();
    assert_eq!(
        completed_scope_match(&selection, None),
        CompletedScopeMatch::None
    );

    let mut active = whole;
    active.state = ReceiveTransferState::Downloading;
    assert_eq!(
        completed_scope_match(&active, None),
        CompletedScopeMatch::None
    );
}

#[test]
fn compact_transfer_subtitle_surfaces_continuation_badges() {
    let mut drift = transfer("drift-1", "inst-a", ReceiveTransferState::Partial, false);
    drift.continuation = ReceiveContinuation::SourceChanged;
    let (drift_subtitle, _) = compact_transfer_subtitle(&drift, Language::English);
    assert!(
        drift_subtitle.contains(Language::English.text(Text::NewLinkNeeded)),
        "expected NewLinkNeeded in subtitle: {drift_subtitle}"
    );

    drift.continuation = ReceiveContinuation::SourceChanged;
    drift.attention = ReceiveTransfer::ATTENTION_CLEANUP_PENDING.into();
    let (cleanup_drift_subtitle, _) = compact_transfer_subtitle(&drift, Language::English);
    assert!(
        cleanup_drift_subtitle.contains(Language::English.text(Text::NeedsCleanup)),
        "expected NeedsCleanup in subtitle: {cleanup_drift_subtitle}"
    );
    assert!(
        cleanup_drift_subtitle.contains(Language::English.text(Text::NewLinkNeeded)),
        "expected NewLinkNeeded alongside NeedsCleanup in subtitle: {cleanup_drift_subtitle}"
    );

    drift.attention.clear();
    drift.continuation = ReceiveContinuation::ShareStopped;
    let (ended_subtitle, _) = compact_transfer_subtitle(&drift, Language::English);
    assert!(
        ended_subtitle.contains(Language::English.text(Text::ShareEnded)),
        "expected ShareEnded in subtitle: {ended_subtitle}"
    );
}

#[test]
fn dock_keeps_real_faults_ahead_of_quiet_share_stopped_and_omits_zero_bytes() {
    let mut real_fault = transfer("err-older", "inst-a", ReceiveTransferState::Failed, false);
    real_fault.continuation = ReceiveContinuation::ShareStopped;
    real_fault.error = Some(Failure::new("receive_failed", "disk full"));

    let mut quiet_stopped = transfer(
        "paused-newer",
        "inst-a",
        ReceiveTransferState::Failed,
        false,
    );
    quiet_stopped.continuation = ReceiveContinuation::ShareStopped;
    quiet_stopped.completed_bytes = 0;
    quiet_stopped.discovered_bytes = 10_000;
    quiet_stopped.discovery_complete = true;
    quiet_stopped.can_resume = false;
    quiet_stopped.can_discard = false;

    let done = transfer("done-1", "inst-a", ReceiveTransferState::Completed, false);

    // Even when the quiet ShareStopped item appears earlier (newer), the real fault wins the dock.
    let model = Model {
        receives: vec![quiet_stopped.clone(), real_fault, done.clone()],
        ..Model::default()
    };
    let dock = select_share_transfer_dock(&model, &session("inst-a"), |_| false).unwrap();
    assert_eq!(dock.primary.operation_id, "err-older");
    assert_eq!(
        dock.represented_ops,
        vec!["err-older", "paused-newer", "done-1"]
    );

    // Without a real fault, the quiet ShareStopped transfer still ranks ahead of Completed history.
    let calm_model = Model {
        receives: vec![done, quiet_stopped.clone()],
        ..Model::default()
    };
    let calm_dock = select_share_transfer_dock(&calm_model, &session("inst-a"), |_| false).unwrap();
    assert_eq!(calm_dock.primary.operation_id, "paused-newer");

    let (subtitle, _) = compact_transfer_subtitle(&quiet_stopped, Language::English);
    assert_eq!(
        subtitle,
        format!(
            "{} · {}",
            Language::English.text(Text::TransferFailed),
            Language::English.text(Text::ShareEnded)
        )
    );
}

#[test]
fn matching_resumable_transfers_returns_empty_when_single_file_session_drifted() {
    let mut drifted_session = session("inst-a");
    drifted_session.single_file_source_changed = true;
    let mut resumable = transfer("ret-1", "inst-a", ReceiveTransferState::Paused, true);
    resumable.can_resume = true;
    let model = Model {
        receives: vec![resumable],
        ..Model::default()
    };
    let matched = matching_resumable_transfers(&model, &drifted_session, None, |_| false);
    assert_eq!(matched.len(), 0);
}
