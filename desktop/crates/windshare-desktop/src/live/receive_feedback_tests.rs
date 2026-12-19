use super::{TransferNotice, transfer_notice};
use windshare_host::{DiscardPrompt, ReceiveTransfer};

fn task(state: &str) -> ReceiveTransfer {
    serde_json::from_value(serde_json::json!({
        "operation_id": "original", "state": state, "destination_root": "folder", "name": "file"
    }))
    .unwrap()
}

#[test]
fn coalesced_launch_uses_terminal_state_and_ignores_history_or_replay() {
    for (state, expected) in [
        ("completed", TransferNotice::Completed),
        ("partial", TransferNotice::Partial),
        ("failed", TransferNotice::Failed),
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
        Some(TransferNotice::Started)
    );
    assert_eq!(transfer_notice(Some(&active), &active, true), None);
    assert_eq!(transfer_notice(None, &task("pausing"), true), None);
    assert_eq!(transfer_notice(None, &active, false), None);
}
