use super::*;
use windows::Win32::Foundation::E_FAIL;

#[test]
fn successful_share_never_requests_language_settings_or_reports_an_error() {
    let status = finish_share(
        IntentId::new(),
        Ok(()),
        |_| unreachable!(),
        |_| unreachable!(),
    );
    assert_eq!(status.unwrap(), ExitCode::SUCCESS);
}

#[test]
fn windows_and_local_fallback_receive_the_same_guidance_once() {
    for reported in [true, false] {
        let reason = AcquisitionError::CloudPlaceholder;
        let localized = "localized guidance";
        let result = finish_share(
            IntentId::new(),
            Err(reason.into()),
            |error| {
                assert_eq!(error.downcast_ref::<AcquisitionError>(), Some(&reason));
                Some(localized.to_owned())
            },
            |message| {
                assert_eq!(message, localized);
                if reported { Ok(()) } else { Err(E_FAIL.into()) }
            },
        );
        if reported {
            assert_eq!(result.unwrap(), ExitCode::FAILURE);
        } else {
            let error = result.unwrap_err();
            assert_eq!(error.to_string(), localized);
            assert_eq!(error.downcast_ref::<AcquisitionError>(), Some(&reason));
        }
    }
}

#[test]
fn unknown_failures_keep_the_windows_diagnostics_and_original_local_error() {
    let failure = anyhow::Error::new(std::io::Error::from(std::io::ErrorKind::NotFound))
        .context("source unavailable");
    let guidance = failure.to_string();
    let details = format!("{failure:#}");
    let error = finish_share(
        IntentId::new(),
        Err(failure),
        |_| None,
        |message| {
            assert_eq!(message, details);
            Err(E_FAIL.into())
        },
    )
    .unwrap_err();
    assert_eq!(error.to_string(), guidance);
    assert!(error.is::<std::io::Error>());
}
