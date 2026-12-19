use crate::feedback::ShellFeedback;
use windshare_host::{
    ActionAck, ActionEvent, ActionRejection, DiscardPrompt, Failure, HostAction, Model,
    ReceiveBlocker, ReceiveCleanupScope, ReceiveTransfer,
};

fn download(request: &str) -> HostAction {
    HostAction::Download {
        operation_id: request.into(),
        session_id: "session".into(),
        selection_fingerprint: 42,
        origin: windshare_host::DownloadOrigin::Direct,
    }
}

fn rejected(action: HostAction, row: &str, code: &str) -> ActionEvent {
    ActionEvent {
        sequence: 1,
        action,
        result: Err(ActionRejection::new(
            Failure::new(code, "rejected"),
            Some(ReceiveBlocker {
                transfer_id: row.into(),
                receive_operation_id: "old".into(),
                started_attempt: 1,
                revision: 5,
            }),
        )),
    }
}

fn accepted(action: HostAction) -> ActionEvent {
    ActionEvent {
        sequence: 2,
        action,
        result: Ok(ActionAck::Accepted),
    }
}

fn task(id: &str, state: &str, started: u64) -> ReceiveTransfer {
    serde_json::from_value(serde_json::json!({
        "operation_id":id, "session_id":"session", "share_instance":"share",
        "name":"file", "destination_root":id, "receive_operation_id":"old",
        "attempt":2, "started_attempt":started, "state":state
    }))
    .unwrap()
}

fn observe(shell: &mut ShellFeedback, rows: Vec<ReceiveTransfer>) {
    let current = Model {
        revision: 7,
        receives: rows,
        ..Model::default()
    };
    shell.reconcile_host(&Model::default(), &current);
}

#[test]
fn redownload_retires_only_its_blocked_launch_even_if_preparation_was_skipped() {
    let mut other = rejected(download("other"), "b", "receive_requires_attention");
    other.sequence = 2;
    let events = [
        rejected(download("first"), "a", "receive_requires_attention"),
        other,
        ActionEvent {
            sequence: 3,
            action: download("third"),
            result: Ok(ActionAck::Download {
                pending_id: 3,
                transfer_id: "c".into(),
            }),
        },
        ActionEvent {
            sequence: 4,
            ..accepted(HostAction::Redownload(
                windshare_host::TransferLaunch::from_transfers("a"),
            ))
        },
    ];
    for boundary in 0..=events.len() {
        let mut shell = ShellFeedback::default();
        shell.apply_host_events(events[..boundary].iter());
        observe(
            &mut shell,
            vec![task("a", "preparing", 1), task("b", "failed", 1)],
        );
        shell.apply_host_events(events[boundary..].iter());
        assert_eq!(shell.host_failures.len(), 2);
        let mut resumed = task("a", "preparing", 2);
        resumed.receive_operation_id.clear();
        observe(&mut shell, vec![resumed, task("b", "failed", 1)]);
        assert_eq!(shell.host_failures.len(), 1);
        observe(&mut shell, vec![task("b", "completed", 2)]);
        assert!(shell.is_empty());
    }
}

#[test]
fn two_sessions_can_be_blocked_by_one_checkpoint_before_either_rejection_is_seen() {
    let mut shell = ShellFeedback::default();
    let next_session = HostAction::Download {
        operation_id: "second".into(),
        session_id: "other".into(),
        selection_fingerprint: 42,
        origin: windshare_host::DownloadOrigin::Direct,
    };
    let events = [
        rejected(download("first"), "a", "receive_requires_attention"),
        ActionEvent {
            sequence: 2,
            ..rejected(next_session, "a", "receive_requires_attention")
        },
    ];
    shell.apply_host_events(events.iter());
    observe(&mut shell, vec![task("a", "failed", 1)]);
    assert_eq!(shell.host_failures.len(), 2);
    shell.dismiss_active_error();
    assert_eq!(shell.host_failures.len(), 1);
    observe(&mut shell, vec![task("a", "completed", 2)]);
    assert!(shell.is_empty());
}

#[test]
fn retry_from_another_entry_point_needs_a_real_start_and_can_finish_immediately() {
    let events = [
        rejected(
            HostAction::ResumeDownload(windshare_host::TransferLaunch::from_transfers("a")),
            "a",
            "command_queue_full",
        ),
        ActionEvent {
            sequence: 2,
            action: download("new"),
            result: Ok(ActionAck::Download {
                pending_id: 2,
                transfer_id: "a".into(),
            }),
        },
    ];
    for state in ["preparing", "downloading", "completed", "failed"] {
        let mut shell = ShellFeedback::default();
        shell.apply_host_events(events.iter());
        observe(&mut shell, vec![task("a", "pausing", 1)]);
        assert!(shell.visible_host_failure().is_some());
        observe(&mut shell, vec![task("a", state, 2)]);
        assert!(shell.is_empty());
    }
}

#[test]
fn cleanup_acknowledgement_confirmation_and_failed_discard_are_not_resolution() {
    let mut shell = ShellFeedback::default();
    shell.apply_host_events(
        [
            rejected(download("blocked"), "a", "receive_requires_attention"),
            accepted(HostAction::Redownload(
                windshare_host::TransferLaunch::from_transfers("a"),
            )),
        ]
        .iter(),
    );
    let mut row = task("a", "failed", 1);
    row.discard_prompt = Some(DiscardPrompt::Redownload {
        request_id: "prompt".into(),
    });
    observe(&mut shell, vec![row.clone()]);
    assert!(shell.visible_host_failure().is_some());
    row.discard_prompt = None;
    row.cleanup_error = Some(Failure::new("discard_failed", "busy"));
    row.cleanup_scope = Some(ReceiveCleanupScope::Output);
    row.can_resume = true;
    observe(&mut shell, vec![row.clone()]);
    assert!(shell.visible_host_failure().is_some());
    row.cleanup_error = None;
    row.cleanup_scope = None;
    observe(&mut shell, vec![row]);
    assert!(shell.is_empty());
}

#[test]
fn discard_failure_follows_the_checkpoint_until_it_is_retired() {
    let mut shell = ShellFeedback::default();
    shell.apply_host_events(
        [
            rejected(HostAction::Discard("a".into()), "a", "request_rejected"),
            accepted(HostAction::Discard("a".into())),
        ]
        .iter(),
    );
    let mut row = task("a", "downloading", 2);
    observe(&mut shell, vec![row.clone()]);
    assert!(shell.visible_host_failure().is_some());
    row.receive_operation_id = "replaced".into();
    observe(&mut shell, vec![row]);
    assert!(shell.is_empty());
}

#[test]
fn restored_inventory_and_late_replies_use_the_row_that_was_blocking() {
    let mut shell = ShellFeedback::default();
    let busy = rejected(download("busy"), "a", "output_operation_already_running");
    shell.apply_host_events(std::iter::once(&busy));
    let mut row = task("a", "downloading", 1);
    row.external_running = true;
    observe(&mut shell, vec![row]);
    assert!(shell.visible_host_failure().is_some());
    observe(&mut shell, vec![task("a", "paused", 1)]);
    assert!(shell.is_empty());

    // A lost reply can arrive after both the new launch and its failure.
    let old = rejected(
        HostAction::Redownload(windshare_host::TransferLaunch::from_transfers("a")),
        "a",
        "request_rejected",
    );
    shell.apply_host_events(std::iter::once(&old));
    observe(&mut shell, vec![task("a", "failed", 2)]);
    assert!(shell.is_empty());
}

#[test]
fn stale_inventory_cannot_dismiss_an_unseen_blocker_but_a_newer_removal_can() {
    let mut shell = ShellFeedback::default();
    shell.apply_host_events(std::iter::once(&rejected(
        download("first"),
        "a",
        "output_needs_attention",
    )));
    let stale = Model {
        revision: 4,
        ..Model::default()
    };
    shell.reconcile_host(&Model::default(), &stale);
    assert!(shell.visible_host_failure().is_some());
    observe(&mut shell, Vec::new());
    assert!(shell.is_empty());
}
