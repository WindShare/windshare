use super::{ShellFeedback, VisibleAlert};
use crate::{feedback::ErrorScope, model::Page};
use windshare_host::{
    ActionAck, ActionEvent, Failure, HostAction, Model, Operation, OperationState, RefreshSource,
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
        Some(VisibleAlert::Command(_, 2))
    ));
    shell.apply_host_events(std::iter::once(&accepted(5, pause)));
    assert!(matches!(
        shell.visible_error(),
        Some(VisibleAlert::Command(_, 1))
    ));
    shell.clear_error_on_navigate(Page::Receive, Page::Share);
    assert!(shell.is_empty());
}

fn rejection(sequence: u64, action: HostAction, code: &str) -> ActionEvent {
    ActionEvent {
        sequence,
        action,
        result: Err(Box::new(Failure::new(code, "rejected"))),
    }
}

fn accepted(sequence: u64, action: HostAction) -> ActionEvent {
    ActionEvent {
        sequence,
        action,
        result: Ok(ActionAck::Accepted),
    }
}

fn download(session: &str, selection: u64) -> HostAction {
    HostAction::Download {
        operation_id: format!("request-{selection}"),
        session_id: session.into(),
        selection,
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
    let item = rejection(1, download("a", 1), "share_stopped");
    let oversize = rejection(
        2,
        download("a", 2),
        Failure::CODE_RECEIVE_SELECTION_TOO_LARGE,
    );
    let changed = accepted(3, download("a", 3));
    shell.apply_host_events([&item, &oversize, &changed].into_iter());
    assert_eq!(shell.visible_host_failure().unwrap().code, "share_stopped");
    shell.apply_host_events(std::iter::once(&rejection(
        4,
        download("a", 4),
        "invalid_selection",
    )));
    shell.selection_edited("other");
    assert_eq!(
        shell.visible_host_failure().unwrap().code,
        "invalid_selection"
    );
    shell.selection_edited("a");
    assert_eq!(shell.visible_host_failure().unwrap().code, "share_stopped");
    let pause = rejection(5, HostAction::Pause("transfer".into()), "busy");
    let browse = rejection(6, HostAction::Browse("a".into()), "browse");
    let close = accepted(7, HostAction::CloseSession);
    shell.apply_host_events([&pause, &browse, &close].into_iter());
    assert_eq!(shell.visible_host_failure().unwrap().code, "busy");
    shell.apply_host_events(std::iter::once(&accepted(
        8,
        HostAction::Discard("transfer".into()),
    )));
    assert_eq!(shell.visible_host_failure().unwrap().code, "share_stopped");
    shell.dismiss_active_error();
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
    let source = RefreshSource::RetainedScan;
    let mut failed = Model::default();
    failed
        .refresh_failures
        .insert(source, Failure::new("retained_scan_failed", "failed"));
    shell.mute_refresh(source);
    shell.reconcile_host(&failed, &failed);
    assert_eq!(shell.visible_host_failure().unwrap().code, "rejected");
    assert!(shell.refresh_muted(source));
    shell.reconcile_host(&failed, &Model::default());
    assert!(!shell.refresh_muted(source));
    shell.mute_refresh(source);
    shell.download_directory_changed();
    assert!(!shell.refresh_muted(source));
    assert_eq!(shell.visible_host_failure().unwrap().code, "rejected");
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
        Some(VisibleAlert::Command(_, 2))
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

#[test]
fn launch_rejection_survives_a_coalesced_close_until_retry() {
    let events = [
        rejection(1, download("old", 1), "invalid_selection"),
        accepted(2, HostAction::CloseSession),
    ];
    for boundary in 0..=events.len() {
        let mut shell = ShellFeedback::default();
        shell.apply_host_events(events[..boundary].iter());
        shell.reset_receive_session();
        shell.apply_host_events(events[boundary..].iter());
        shell.reconcile_host(&Model::default(), &Model::default());
        shell.selection_edited("next");
        shell.clear_error_on_navigate(Page::Receive, Page::Transfers);
        assert_eq!(
            shell.visible_host_failure().unwrap().code,
            "invalid_selection"
        );
        shell.apply_host_events(std::iter::once(&accepted(3, download("old", 1))));
        assert!(shell.is_empty());
    }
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
