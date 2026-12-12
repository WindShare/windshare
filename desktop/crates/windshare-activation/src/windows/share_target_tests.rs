use super::*;
use windows::Win32::Foundation::E_FAIL;

#[test]
fn a_reported_share_failure_ends_the_process_without_local_reporting() {
    let failure = anyhow::anyhow!(SAVE_LOCALLY);
    let status = finish_share(IntentId::new(), Err(failure), |message| {
        assert_eq!(message, SAVE_LOCALLY);
        Ok(())
    })
    .unwrap();
    assert_eq!(status, ExitCode::FAILURE);
}

#[test]
fn failed_windows_notification_returns_the_original_reason_to_the_caller() {
    let failure = anyhow::anyhow!(SAVE_LOCALLY);
    let error = finish_share(IntentId::new(), Err(failure), |_| Err(E_FAIL.into())).unwrap_err();
    assert_eq!(error.to_string(), SAVE_LOCALLY);
}
