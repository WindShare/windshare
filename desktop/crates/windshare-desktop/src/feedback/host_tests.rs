use super::{CommandNotice, ShellFeedback, VisibleAlert};
use crate::{feedback::ErrorScope, model::Page};
use windshare_host::{
    ActionAck, ActionEvent, DownloadOrigin, Failure, HostAction, Model, Operation, OperationState,
    RefreshSource, TransferLaunch,
};

#[test]
fn retries_keep_their_own_lifetime_within_a_group() {
    let mut shell = ShellFeedback::default();
    let pause = HostAction::Pause("a".into());
    let first = rejection(1, pause.clone(), "busy");
    shell.apply_host_events(std::iter::once(&first));
    let id = shell.visible_error().unwrap().id();
    shell.apply_host_events(std::iter::once(&accepted(2, HostAction::Pause("b".into()))));
    assert_eq!(shell.dismiss_active_error(), Some(id));
    assert!(shell.is_empty());

    shell.apply_host_events(
        [
            rejection(3, pause.clone(), "busy"),
            rejection(4, HostAction::ClearCompleted, "busy"),
        ]
        .iter(),
    );
    assert!(!shell.dismiss_error(id));
    assert!(matches!(
        shell.visible_error(),
        Some(VisibleAlert::Command(_, CommandNotice::Operation, 2))
    ));
    shell.apply_host_events(std::iter::once(&accepted(5, pause)));
    assert!(matches!(
        shell.visible_error(),
        Some(VisibleAlert::Command(_, CommandNotice::Operation, 1))
    ));
    shell.clear_error_on_navigate(Page::Receive, Page::Share);
    assert!(shell.is_empty());
}

fn rejection(sequence: u64, action: HostAction, code: &str) -> ActionEvent {
    ActionEvent {
        sequence,
        action,
        result: Err(windshare_host::ActionRejection::new(
            Failure::new(code, "rejected"),
            None,
        )),
    }
}

fn accepted(sequence: u64, action: HostAction) -> ActionEvent {
    ActionEvent {
        sequence,
        result: Ok(match &action {
            HostAction::Download { operation_id, .. } => ActionAck::Download {
                pending_id: sequence,
                transfer_id: operation_id.clone(),
            },
            _ => ActionAck::Accepted,
        }),
        action,
    }
}

fn download(session: &str, selection_fingerprint: u64) -> HostAction {
    HostAction::Download {
        operation_id: format!("request-{session}-{selection_fingerprint}"),
        session_id: session.into(),
        selection_fingerprint,
        origin: DownloadOrigin::Direct,
    }
}

fn checked(session: &str, selection_fingerprint: u64, revision: u64) -> HostAction {
    HostAction::Download {
        operation_id: format!("checked-{session}-{revision}"),
        session_id: session.into(),
        selection_fingerprint,
        origin: DownloadOrigin::Checked { revision },
    }
}

fn browsing(session: &str, share: &str) -> Model {
    Model {
        receive_session: Some(
            serde_json::from_value(serde_json::json!({
                "session_id": session, "state": "connected", "share_instance": share,
            }))
            .unwrap(),
        ),
        ..Model::default()
    }
}

#[test]
fn outstanding_commands_do_not_depend_on_observer_batch_boundaries() {
    let events = [
        rejection(1, HostAction::Pause("a".into()), "first"),
        rejection(2, HostAction::Pause("b".into()), "second"),
        accepted(3, HostAction::Pause("b".into())),
    ];
    for boundary in 0..=events.len() {
        let mut shell = ShellFeedback::default();
        shell.apply_host_events(events[..boundary].iter());
        shell.apply_host_events(events[boundary..].iter());
        assert_eq!(shell.visible_host_failure().unwrap().code, "first");
    }
    let mut shell = ShellFeedback::default();
    for event in &events {
        shell.apply_host_events(std::iter::once(event));
    }
    assert_eq!(shell.visible_host_failure().unwrap().code, "first");
    shell.apply_host_events(events[1..2].iter());
    let id = shell.visible_error().unwrap().id();
    assert!(shell.dismiss_error(id));
    assert!(!shell.dismiss_error(id));
    assert_eq!(shell.visible_host_failure().unwrap().code, "first");
}

#[test]
fn corrected_selection_and_closed_session_retire_only_their_own_errors() {
    let mut shell = ShellFeedback::default();
    shell.reconcile_host(&Model::default(), &browsing("a", "share"));
    let item = rejection(1, download("a", 1), "share_stopped");
    let oversize = rejection(
        2,
        checked("a", 2, 7),
        Failure::CODE_RECEIVE_SELECTION_TOO_LARGE,
    );
    shell.apply_host_events([&item, &oversize].into_iter());
    shell.sync_selection(("other", 8));
    assert!(matches!(
        shell.present_error(),
        Some(VisibleAlert::Command(_, CommandNotice::CheckedDownload, 1))
    ));
    shell.sync_selection(("a", 8));
    assert_eq!(shell.visible_host_failure().unwrap().code, "share_stopped");
    assert!(matches!(
        shell.present_error(),
        Some(VisibleAlert::Command(_, CommandNotice::Download, 1))
    ));
    let pause = rejection(5, HostAction::Pause("transfer".into()), "busy");
    let browse = rejection(6, HostAction::Browse("a".into()), "browse");
    let close = accepted(7, HostAction::CloseSession);
    shell.apply_host_events([&pause, &browse].into_iter());
    shell.reset_receive_session();
    shell.apply_host_events(std::iter::once(&close));
    assert_eq!(shell.visible_host_failure().unwrap().code, "busy");
    shell.apply_host_events(std::iter::once(&accepted(
        8,
        HostAction::Discard("transfer".into()),
    )));
    assert!(shell.is_empty());
}

#[test]
fn quick_downloads_cannot_retire_an_unchanged_checked_selection() {
    let code = Failure::CODE_RECEIVE_SELECTION_TOO_LARGE;
    let events = [
        rejection(1, checked("a", 2, 7), code),
        accepted(2, download("a", 3)),
        accepted(3, download("a", 2)),
        accepted(4, checked("a", 2, 6)),
    ];
    for boundary in 0..=events.len() {
        let mut shell = ShellFeedback::default();
        shell.reconcile_host(&Model::default(), &browsing("a", "share"));
        for batch in [&events[..boundary], &events[boundary..]] {
            shell.apply_host_events(batch.iter());
            shell.sync_selection(("a", 7));
            let _ = shell.present_error();
        }
        assert_eq!(shell.visible_host_failure().unwrap().code, code);
        shell.apply_host_events(std::iter::once(&accepted(5, checked("a", 2, 7))));
        assert!(shell.is_empty());
    }
}

#[test]
fn a_new_edit_invalidates_local_validation_on_either_side_of_observer_delivery() {
    let error = rejection(
        1,
        checked("a", 1, 7),
        Failure::CODE_RECEIVE_SELECTION_TOO_LARGE,
    );
    for edited_first in [false, true] {
        let mut shell = ShellFeedback::default();
        shell.reconcile_host(&Model::default(), &browsing("a", "share"));
        if edited_first {
            shell.sync_selection(("a", 8));
        }
        shell.apply_host_events(std::iter::once(&error));
        shell.sync_selection(("a", 8));
        assert!(shell.is_empty());
    }
}

#[test]
fn a_late_submitted_rejection_cannot_replace_the_next_selection_problem() {
    let code = Failure::CODE_RECEIVE_SELECTION_TOO_LARGE;
    let mut shell = ShellFeedback::default();
    shell.reconcile_host(&Model::default(), &browsing("a", "share"));
    // The submitted batch was cleared on enqueue. A different batch now fails locally.
    shell.sync_selection(("a", 8));
    shell.apply_host_events(
        [
            rejection(1, checked("a", 2, 9), code),
            rejection(2, checked("a", 1, 7), "invalid_selection"),
        ]
        .iter(),
    );
    shell.sync_selection(("a", 9));
    assert_eq!(
        shell.visible_host_failure().unwrap().code,
        "invalid_selection"
    );
    assert!(matches!(
        shell.present_error(),
        Some(VisibleAlert::Command(_, CommandNotice::CheckedDownload, 1))
    ));
    shell.apply_host_events(std::iter::once(&accepted(3, checked("a", 1, 10))));
    assert_eq!(shell.visible_host_failure().unwrap().code, code);
    shell.sync_selection(("a", 11));
    assert!(shell.is_empty());
}

#[test]
fn direct_and_checked_errors_with_the_same_reason_have_independent_dismissals() {
    let mut shell = ShellFeedback::default();
    shell.reconcile_host(&Model::default(), &browsing("a", "share"));
    let code = Failure::CODE_RECEIVE_SELECTION_TOO_LARGE;
    shell.apply_host_events(
        [
            rejection(1, checked("a", 2, 7), code),
            rejection(2, download("a", 3), code),
        ]
        .iter(),
    );
    assert!(matches!(
        shell.present_error(),
        Some(VisibleAlert::Command(_, CommandNotice::Download, 1))
    ));
    shell.dismiss_active_error();
    assert!(matches!(
        shell.present_error(),
        Some(VisibleAlert::Command(_, CommandNotice::CheckedDownload, 1))
    ));
    shell.sync_selection(("a", 8));
    assert!(shell.is_empty());
}

#[test]
fn rejected_download_outlives_explorer_and_scan_recovery() {
    let mut shell = ShellFeedback::default();
    shell.apply_host_events(std::iter::once(&rejection(
        1,
        download("old", 1),
        "rejected",
    )));
    let mut failed = Model::default();
    failed.refresh_failures.update(
        RefreshSource::RetainedScan,
        Some(Failure::new("retained_scan_failed", "failed")),
    );
    let id = failed.refresh_failures.active().next().unwrap().1.id;
    let scan_visible = |shell: &ShellFeedback| {
        !shell
            .refreshes
            .select(
                &failed,
                Page::Receive,
                crate::model::SettingsSection::General,
                None,
                &[],
            )
            .is_empty()
    };
    shell.refreshes.dismiss(&failed, id);
    shell.reconcile_host(&failed, &failed);
    assert!(!scan_visible(&shell));
    assert_eq!(shell.visible_host_failure().unwrap().code, "rejected");
    shell.reconcile_host(&failed, &Model::default());
    assert!(scan_visible(&shell));
    shell.refreshes.dismiss(&failed, id);
    shell.download_directory_changed();
    assert!(scan_visible(&shell));
    assert_eq!(shell.visible_host_failure().unwrap().code, "rejected");
}

#[test]
fn hiding_automatic_account_failure_does_not_hide_a_manual_retry() {
    let mut shell = ShellFeedback::default();
    let mut model = Model::default();
    let retry = rejection(1, HostAction::RetryAccountSelection, "unavailable");
    let error = retry.result.as_ref().unwrap_err().failure.as_ref();
    model
        .refresh_failures
        .update(RefreshSource::AccountSelection, Some(error.clone()));
    let id = model.refresh_failures.active().next().unwrap().1.id;
    shell.refreshes.dismiss(&model, id);
    shell.download_directory_changed();
    shell.apply_host_events(std::iter::once(&retry));
    assert_eq!(shell.visible_host_failure(), Some(error));
    shell.dismiss_active_error();
    assert_eq!(
        shell.refreshes.select(
            &model,
            Page::Share,
            crate::model::SettingsSection::Account,
            None,
            &[]
        ),
        Vec::new()
    );
}

#[test]
fn dismissing_a_reason_keeps_other_reasons_and_local_errors() {
    let mut shell = ShellFeedback::default();
    let local = shell
        .show_error(ErrorScope::DownloadDirectory, "directory")
        .unwrap();
    shell.apply_host_events(
        [
            rejection(1, HostAction::Pause("a".into()), "busy"),
            rejection(2, HostAction::ClearCompleted, "unavailable"),
            rejection(3, HostAction::Pause("b".into()), "busy"),
        ]
        .iter(),
    );
    assert!(!shell.dismiss_error(local));
    assert!(matches!(
        shell.visible_error(),
        Some(VisibleAlert::Command(_, CommandNotice::Operation, 2))
    ));
    shell.dismiss_active_error();
    assert_eq!(shell.visible_host_failure().unwrap().code, "unavailable");
    shell.dismiss_active_error();
    assert_eq!(shell.visible_error().unwrap().id(), local);
    shell.apply_host_events(std::iter::once(&rejection(
        4,
        HostAction::Browse("stale".into()),
        "unavailable",
    )));
    shell.reconcile_host(&Model::default(), &Model::default());
    assert_eq!(shell.visible_error().unwrap().id(), local);
}

fn receive_launches(session: &str) -> [HostAction; 3] {
    let launch = TransferLaunch::from_receive("task", session);
    [
        download(session, 1),
        HostAction::ResumeDownload(launch.clone()),
        HostAction::Redownload(launch),
    ]
}

#[test]
fn all_receive_launches_follow_the_initiating_session_when_the_task_survives_it() {
    let first = browsing("rs:1", "a");
    for next in [browsing("rs:2", "a"), browsing("rs:2", "b")] {
        for action in receive_launches("rs:1") {
            let event = rejection(1, action, "busy");
            let mut shown = ShellFeedback::default();
            shown.reconcile_host(&Model::default(), &first);
            shown.apply_host_events(std::iter::once(&event));
            assert!(matches!(
                shown.present_error(),
                Some(VisibleAlert::Command(_, CommandNotice::Download, 1))
            ));
            shown.reconcile_host(&first, &next);
            assert!(shown.is_empty());

            for late in [false, true] {
                let mut shell = ShellFeedback::default();
                shell.reconcile_host(&Model::default(), &first);
                if !late {
                    shell.apply_host_events(std::iter::once(&event));
                    shell.clear_error_on_navigate(Page::Receive, Page::Transfers);
                }
                shell.reset_receive_session();
                shell.reconcile_host(&first, &next);
                if late {
                    shell.apply_host_events(std::iter::once(&event));
                }
                assert!(matches!(
                    shell.present_error(),
                    Some(VisibleAlert::Command(_, CommandNotice::PreviousDownload, 1))
                ));
                shell.dismiss_active_error();
                shell.reconcile_host(&next, &next);
                assert!(shell.is_empty());
            }
        }
    }
}

#[test]
fn identical_rejections_cannot_consume_other_sessions_or_transfer_rows() {
    let first = browsing("rs:1", "a");
    let second = browsing("rs:2", "a");
    for restart in [HostAction::ResumeDownload, HostAction::Redownload] {
        let mut shell = ShellFeedback::default();
        shell.reconcile_host(&Model::default(), &first);
        let old = restart(TransferLaunch::from_receive("task", "rs:1"));
        shell.apply_host_events(std::iter::once(&rejection(1, old, "busy")));
        shell.reconcile_host(&first, &second);
        shell.apply_host_events(
            [
                rejection(
                    2,
                    restart(TransferLaunch::from_receive("task", "rs:2")),
                    "busy",
                ),
                rejection(3, restart(TransferLaunch::from_transfers("task")), "busy"),
                rejection(4, restart(TransferLaunch::from_transfers("other")), "busy"),
            ]
            .iter(),
        );
        for expected in [
            CommandNotice::TransferDownload("other"),
            CommandNotice::TransferDownload("task"),
            CommandNotice::Download,
            CommandNotice::PreviousDownload,
        ] {
            let Some(VisibleAlert::Command(_, notice, 1)) = shell.present_error() else {
                panic!("missing or wrongly grouped {expected:?}");
            };
            assert_eq!(notice, expected);
            shell.dismiss_active_error();
        }
        assert!(shell.is_empty());
    }
}

#[test]
fn changing_receive_sessions_and_the_default_directory_does_not_resolve_a_transfer() {
    let first = browsing("rs:1", "a");
    let next = browsing("rs:2", "b");
    let mut shell = ShellFeedback::default();
    shell.reconcile_host(&Model::default(), &first);
    let action = HostAction::ResumeDownload(TransferLaunch::from_transfers("task"));
    shell.apply_host_events(std::iter::once(&rejection(
        1,
        action,
        "invalid_destination",
    )));
    shell.clear_error_on_navigate(Page::Transfers, Page::Receive);
    let id = shell.present_error().unwrap().id();
    shell.reset_receive_session();
    shell.reconcile_host(&first, &next);
    shell.download_directory_changed();
    assert_eq!(shell.visible_error().unwrap().id(), id);
}

#[test]
fn delivered_rejections_retire_on_close_or_replacement_even_when_reopening_the_same_link() {
    let first = browsing("rs:1", "a");
    for next in [browsing("rs:2", "a"), browsing("rs:2", "b")] {
        for explicit_close in [false, true] {
            let mut shell = ShellFeedback::default();
            shell.reconcile_host(&Model::default(), &first);
            shell.apply_host_events(
                [
                    rejection(1, download("rs:1", 1), "busy"),
                    rejection(2, download("rs:1", 2), "busy"),
                ]
                .iter(),
            );
            assert!(matches!(
                shell.present_error(),
                Some(VisibleAlert::Command(_, CommandNotice::Download, 2))
            ));
            shell.clear_error_on_navigate(Page::Receive, Page::Transfers);
            shell.reconcile_host(&first, &first);
            assert!(shell.visible_host_failure().is_some());
            if explicit_close {
                shell.reset_receive_session();
                assert!(shell.is_empty());
                shell.reconcile_host(&first, &Model::default());
                shell.reconcile_host(&Model::default(), &next);
            } else {
                shell.reconcile_host(&first, &next);
            }
            assert!(shell.is_empty());
            shell.apply_host_events(std::iter::once(&accepted(3, download("rs:2", 1))));
            assert!(shell.is_empty());
        }
    }
}

#[test]
fn undelivered_launch_failure_survives_every_close_batch_boundary_once() {
    let first = browsing("rs:1", "a");
    let next = browsing("rs:2", "a");
    let events = [
        rejection(1, download("rs:1", 1), "invalid_selection"),
        accepted(2, HostAction::CloseSession),
    ];
    for boundary in 0..=events.len() {
        let mut shell = ShellFeedback::default();
        shell.reconcile_host(&Model::default(), &first);
        shell.apply_host_events(events[..boundary].iter());
        let _ = shell.visible_host_failure();
        shell.reset_receive_session();
        shell.reconcile_host(&first, &next);
        shell.apply_host_events(events[boundary..].iter());
        shell.sync_selection(("rs:2", 1));
        shell.clear_error_on_navigate(Page::Receive, Page::Transfers);
        shell.apply_host_events(std::iter::once(&accepted(3, download("rs:2", 1))));
        assert!(matches!(
            shell.present_error(),
            Some(VisibleAlert::Command(_, CommandNotice::PreviousDownload, 1))
        ));
        let id = shell.visible_error().unwrap().id();
        shell.reconcile_host(&next, &next);
        assert!(shell.dismiss_error(id));
        shell.reconcile_host(&next, &next);
        assert!(shell.is_empty());
    }
}

#[test]
fn late_failure_before_close_ack_is_not_reattached_by_progress_updates() {
    let first = browsing("rs:1", "a");
    let mut shell = ShellFeedback::default();
    shell.reconcile_host(&Model::default(), &first);
    shell.reset_receive_session();
    shell.apply_host_events(std::iter::once(&rejection(1, download("rs:1", 1), "busy")));
    shell.reconcile_host(&first, &first);
    assert!(matches!(
        shell.present_error(),
        Some(VisibleAlert::Command(_, CommandNotice::PreviousDownload, 1))
    ));
    shell.reconcile_host(&first, &Model::default());
    assert!(shell.visible_host_failure().is_some());
    shell.reconcile_host(&Model::default(), &browsing("rs:2", "b"));
    assert!(shell.is_empty());
}

#[test]
fn repairing_the_directory_cannot_silently_drop_a_late_rejection() {
    let mut shell = ShellFeedback::default();
    let next = browsing("rs:2", "b");
    shell.reconcile_host(&browsing("rs:1", "a"), &next);
    shell.apply_host_events(std::iter::once(&rejection(
        1,
        download("rs:1", 1),
        "invalid_destination",
    )));
    shell.clear_error_on_navigate(Page::Receive, Page::Settings);
    shell.download_directory_changed();
    shell.clear_error_on_navigate(Page::Settings, Page::Receive);
    assert!(matches!(
        shell.present_error(),
        Some(VisibleAlert::Command(_, CommandNotice::PreviousDownload, 1))
    ));
    shell.apply_host_events(std::iter::once(&accepted(2, download("rs:2", 1))));
    assert!(shell.is_empty());
}

#[test]
fn same_reason_from_another_session_cannot_group_or_dismiss_an_unseen_failure() {
    let first = browsing("rs:1", "a");
    let next = browsing("rs:2", "b");
    let mut shell = ShellFeedback::default();
    shell.reconcile_host(&Model::default(), &first);
    shell.apply_host_events(std::iter::once(&rejection(1, download("rs:1", 1), "busy")));
    shell.reconcile_host(&first, &next);
    shell.apply_host_events(std::iter::once(&rejection(2, download("rs:2", 1), "busy")));
    assert!(matches!(
        shell.present_error(),
        Some(VisibleAlert::Command(_, CommandNotice::Download, 1))
    ));
    shell.dismiss_active_error();
    assert!(matches!(
        shell.present_error(),
        Some(VisibleAlert::Command(_, CommandNotice::PreviousDownload, 1))
    ));
    shell.show_error(ErrorScope::Share, "new error");
    shell.dismiss_active_error();
    assert!(shell.is_empty());
}

#[test]
fn publication_resolves_only_its_own_recovery_errors() {
    let mut shell = ShellFeedback::default();
    shell.apply_host_events(
        [
            rejection(1, HostAction::Stop("a".into()), "stop"),
            rejection(2, HostAction::ResumeShare("b".into()), "network"),
            rejection(3, HostAction::SwitchRelay("a".into()), "relay"),
        ]
        .iter(),
    );
    let mut live = Model::default();
    live.operations.push(Operation {
        id: "a".into(),
        paths: Vec::new(),
        state: OperationState::Accepted(Box::new(serde_json::from_value(serde_json::json!({
            "operation_id": "a", "state": "sharing", "task_id": "task", "url": "https://example.org"
        })).unwrap())),
    });
    shell.reconcile_host(&Model::default(), &live);
    assert_eq!(shell.visible_host_failure().unwrap().code, "network");
    shell.focus_share(Some("b"));
    assert_eq!(shell.visible_host_failure().unwrap().code, "network");
    shell.focus_share(Some("c"));
    assert_eq!(shell.visible_host_failure().unwrap().code, "stop");
}
