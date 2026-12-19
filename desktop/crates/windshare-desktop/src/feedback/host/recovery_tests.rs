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
    rejected_at(action, row, code, 1)
}

fn rejected_at(action: HostAction, row: &str, code: &str, started_attempt: u64) -> ActionEvent {
    ActionEvent {
        sequence: 1,
        action,
        result: Err(ActionRejection::new(
            Failure::new(code, "rejected"),
            Some(ReceiveBlocker {
                transfer_id: row.into(),
                receive_operation_id: "old".into(),
                started_attempt,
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

fn external_rejection() -> ActionEvent {
    rejected_at(
        download("busy"),
        "a",
        Failure::CODE_OUTPUT_OPERATION_ALREADY_RUNNING,
        0,
    )
}

fn external_task(running: bool) -> ReceiveTransfer {
    let mut row = task("a", if running { "downloading" } else { "paused" }, 0);
    row.attempt = 0;
    row.retained = true;
    row.external_running = running;
    row.can_resume = !running;
    row
}

#[test]
fn external_release_retires_a_rejection_already_shown() {
    let mut shell = ShellFeedback::default();
    shell.apply_host_events(std::iter::once(&external_rejection()));
    observe(&mut shell, vec![external_task(true)]);
    assert!(shell.present_error().is_some());
    observe(&mut shell, vec![external_task(false)]);
    assert!(shell.is_empty());
}

#[test]
fn external_release_preserves_one_unseen_rejection_across_refreshes() {
    for saw_external_task in [false, true] {
        let mut shell = ShellFeedback::default();
        shell.apply_host_events(std::iter::once(&external_rejection()));
        if saw_external_task {
            observe(&mut shell, vec![external_task(true)]);
        }
        let id = shell.visible_error().unwrap().id();
        observe(&mut shell, vec![external_task(false)]);
        assert_eq!(shell.present_error().unwrap().id(), id);
        observe(
            &mut shell,
            vec![external_task(false), task("b", "downloading", 2)],
        );
        assert!(shell.dismiss_error(id));
        observe(&mut shell, vec![external_task(false)]);
        assert!(shell.is_empty());
    }
}

#[test]
fn a_covered_rejection_is_shown_once_in_the_current_session() {
    let mut shell = ShellFeedback::default();
    let released = Model {
        revision: 7,
        receives: vec![external_task(false)],
        receive_session: Some(
            serde_json::from_value(serde_json::json!({
                "session_id": "session", "state": "connected", "share_instance": "share"
            }))
            .unwrap(),
        ),
        ..Model::default()
    };
    shell.apply_host_events(std::iter::once(&external_rejection()));
    let cover = shell
        .show_error(crate::feedback::ErrorScope::Share, "cover")
        .unwrap();
    shell.reconcile_host(&Model::default(), &released);
    assert!(shell.dismiss_error(cover));
    assert!(shell.present_error().is_some());

    shell.apply_host_events(std::iter::once(&accepted(HostAction::Download {
        operation_id: "other".into(),
        session_id: "session".into(),
        selection_fingerprint: 73,
        origin: windshare_host::DownloadOrigin::Direct,
    })));
    assert!(shell.visible_host_failure().is_some());
    let newer = shell
        .show_error(crate::feedback::ErrorScope::Share, "newer")
        .unwrap();
    assert!(shell.dismiss_error(newer));
    assert!(shell.is_empty());
}

#[test]
fn repeated_external_refusals_replace_the_unseen_rejection() {
    let mut shell = ShellFeedback::default();
    shell.apply_host_events(std::iter::once(&external_rejection()));
    observe(&mut shell, vec![external_task(false)]);
    let first_id = shell.visible_error().unwrap().id();

    let retry = ActionEvent {
        sequence: 2,
        ..external_rejection()
    };
    shell.apply_host_events(std::iter::once(&retry));
    observe(&mut shell, vec![external_task(true)]);
    assert_eq!(shell.host_failures.len(), 1);
    assert_ne!(shell.present_error().unwrap().id(), first_id);
    observe(&mut shell, vec![external_task(false)]);
    assert!(shell.is_empty());
}

#[test]
fn a_real_restart_or_completion_retires_an_unseen_external_rejection() {
    for released_first in [false, true] {
        for row in [
            task("a", "preparing", 1),
            task("a", "failed", 1),
            task("a", "completed", 0),
        ] {
            let mut shell = ShellFeedback::default();
            shell.apply_host_events(std::iter::once(&external_rejection()));
            if released_first {
                observe(&mut shell, vec![external_task(false)]);
                assert!(shell.visible_host_failure().is_some());
            }
            observe(&mut shell, vec![row]);
            assert!(shell.is_empty());
        }
    }
}

#[test]
fn a_lost_reply_can_arrive_after_both_the_new_launch_and_its_failure() {
    let mut shell = ShellFeedback::default();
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
