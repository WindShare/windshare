use super::{DownloadNotice, ReceiveChange, ReceiveTransitions, transfer_notice};
use crate::{
    ActionAck, DiscardPrompt, DownloadOrigin, HostAction, Model, PendingReceiveStart,
    ReceiveTransfer,
};

fn task(state: &str) -> ReceiveTransfer {
    serde_json::from_value(serde_json::json!({
        "operation_id": "original", "state": state, "destination_root": "folder", "name": "file"
    }))
    .unwrap()
}

#[test]
fn coalesced_launch_uses_terminal_state_and_ignores_history_or_replay() {
    for (state, expected) in [
        ("completed", DownloadNotice::Completed("folder")),
        ("partial", DownloadNotice::Partial),
        ("failed", DownloadNotice::Failed),
    ] {
        let current = task(state);
        assert_eq!(transfer_notice(None, &current, true), Some(expected));
        assert_eq!(
            transfer_notice(Some(&task("downloading")), &current, false),
            Some(expected)
        );
        assert_eq!(transfer_notice(None, &current, false), None);
        assert_eq!(transfer_notice(Some(&current), &current, true), None);
        let mut retry = current.clone();
        retry.attempt += 1;
        for accepted in [false, true] {
            assert_eq!(
                transfer_notice(Some(&current), &retry, accepted),
                Some(expected)
            );
            assert_eq!(transfer_notice(Some(&retry), &retry, accepted), None);
        }
    }
}

#[test]
fn confirmation_restoring_an_old_failure_is_not_a_failed_redownload() {
    let mut restored = task("failed");
    restored.attempt = 2;
    restored.discard_prompt = Some(DiscardPrompt::Redownload {
        request_id: "retry".into(),
    });
    for previous in [task("failed"), task("preparing")] {
        assert_eq!(transfer_notice(Some(&previous), &restored, true), None);
    }
}

#[test]
fn only_a_newly_active_download_gets_a_start_notice() {
    let active = task("downloading");
    assert_eq!(
        transfer_notice(Some(&task("paused")), &active, true),
        Some(DownloadNotice::Started)
    );
    assert_eq!(transfer_notice(Some(&active), &active, true), None);
    assert_eq!(transfer_notice(None, &task("pausing"), true), None);
    assert_eq!(transfer_notice(None, &active, false), None);
}

fn first_snapshot() -> Model {
    let mut row = task("completed");
    row.attempt = 1;
    row.destination = "actual-output".into();
    Model {
        receives: vec![row],
        pending_receive_starts: [
            (1, PendingReceiveStart::Unscoped),
            (2, PendingReceiveStart::Unscoped),
        ]
        .into(),
        ..Model::default()
    }
}

fn acknowledge(model: &mut Model, pending_id: u64, transfer_id: &str) {
    assert!(model.pending_receive_starts.remove(&pending_id).is_some());
    model.action_events.push(
        HostAction::Download {
            operation_id: format!("request-{pending_id}"),
            session_id: "browser".into(),
            selection_fingerprint: 42,
            origin: DownloadOrigin::Direct,
        },
        Ok(ActionAck::Download {
            pending_id,
            transfer_id: transfer_id.into(),
        }),
    );
}

#[test]
fn reused_row_waits_for_its_own_receipt_and_cannot_be_announced_twice() {
    for first_target in ["unrelated", "original"] {
        let mut transitions = ReceiveTransitions::default();
        let initial = first_snapshot();
        let mut first = initial.clone();
        acknowledge(&mut first, 1, first_target);
        let mut second = first.clone();
        acknowledge(&mut second, 2, "original");

        let mut outcomes = Vec::new();
        let frames = [&Model::default(), &initial, &first, &second];
        for pair in frames.windows(2) {
            transitions.observe(pair[0], pair[1], |_, change| {
                outcomes.push((pair[1].action_events.sequence(), change));
            });
        }
        let expected = if first_target == "original" { 1 } else { 2 };
        assert_eq!(
            outcomes,
            [(
                expected,
                ReceiveChange::Download(DownloadNotice::Completed("actual-output"))
            )]
        );
        assert!(transitions.awaiting.is_empty());
    }
}

#[test]
fn later_launch_cannot_claim_history_even_while_an_older_request_is_outstanding() {
    let mut transitions = ReceiveTransitions::default();
    let initial = first_snapshot();
    let mut newer = initial.clone();
    newer
        .pending_receive_starts
        .insert(3, PendingReceiveStart::Unscoped);
    let mut confirmed = newer.clone();
    acknowledge(&mut confirmed, 3, "original");
    let mut settled = confirmed.clone();
    settled.pending_receive_starts.clear();
    for pair in [&Model::default(), &initial, &newer, &confirmed, &settled].windows(2) {
        transitions.observe(pair[0], pair[1], |_, change| panic!("stale {change:?}"));
    }
    assert!(transitions.awaiting.is_empty());
}

#[test]
fn retry_supersedes_an_unconfirmed_attempt_and_receipts_cannot_replay_it() {
    let mut transitions = ReceiveTransitions::default();
    let initial = first_snapshot();
    let mut retry = initial.clone();
    retry.receives[0].attempt += 1;
    let mut confirmed = retry.clone();
    acknowledge(&mut confirmed, 1, "original");
    let mut counts = Vec::new();
    for pair in [&Model::default(), &initial, &retry, &confirmed].windows(2) {
        transitions.observe(pair[0], pair[1], |row, _| {
            counts.push((row.attempt, pair[1].action_events.sequence()));
        });
    }
    assert_eq!(counts, [(2, 0)]);
    assert!(transitions.awaiting.is_empty());
}

#[test]
fn dismissed_rows_and_ineligible_snapshots_disarm_delayed_receipts() {
    let initial = first_snapshot();
    let mut dismissed = initial.clone();
    dismissed.receives.clear();
    let mut retained = initial.clone();
    retained.receives[0].retained = true;
    let mut external = initial.clone();
    external.receives[0].external_running = true;
    let mut changed = initial.clone();
    changed.session_id = Some("another-host".into());
    for next in [dismissed, retained, external, changed] {
        let mut transitions = ReceiveTransitions::default();
        transitions.observe(&Model::default(), &initial, |_, _| panic!("early outcome"));
        transitions.observe(&initial, &next, |_, _| panic!("stale outcome"));
        assert!(transitions.awaiting.is_empty());
    }
}
