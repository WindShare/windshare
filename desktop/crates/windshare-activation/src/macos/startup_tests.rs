use super::{FailureEndpoint, MAX_FAILURE_BYTES, StartupFailure, StartupFeedback};
use crate::{
    Activation,
    launch::{self, Launch, LaunchKind, LaunchOrigin, StartupMode, StartupReporter},
    macos::bundle::CliLauncher,
};
use std::{ffi::OsString, path::Path};

#[test]
fn bundle_reports_to_its_launcher_without_changing_the_window_request() {
    let launcher = FailureEndpoint::new();
    for compact in [false, true] {
        let mut args = vec![OsString::from(launcher.argument())];
        if compact {
            args.push(launch::COMPACT_FLAG.into());
        }
        let StartupMode::Standard(arguments) = launch::inspect(args) else {
            panic!("bundle must run in place");
        };
        assert_eq!(arguments.kind(), LaunchKind::UserFacing);
        assert_eq!(
            arguments.reporter(LaunchOrigin::Desktop),
            StartupReporter::Launcher(launcher)
        );
        let command = LaunchOrigin::InstalledCli(CliLauncher::Wrapper);
        assert_eq!(arguments.reporter(command), StartupReporter::Local(command));
        assert!(matches!(
            arguments.parse(Path::new("/")).unwrap(),
            Launch::Application { activation: Activation::ShowWindow, compact: actual }
                if actual == compact
        ));
    }
}

#[test]
fn unavailable_inbox_keeps_the_launcher_responsible_for_the_fallback() {
    let (args, inbox) = StartupFeedback::Launcher.arguments(true, |_| {
        Err::<(), _>(anyhow::anyhow!("runtime directory unavailable"))
    });
    assert!(inbox.is_none());
    let StartupMode::Standard(arguments) = launch::inspect(args.into_iter().map(OsString::from))
    else {
        panic!("expected a desktop launch");
    };
    assert!(matches!(
        arguments.reporter(LaunchOrigin::Desktop),
        StartupReporter::Launcher(_)
    ));
    assert!(matches!(
        arguments.parse(Path::new("/")).unwrap(),
        Launch::Application {
            activation: Activation::ShowWindow,
            compact: true
        }
    ));
    let (args, inbox) = StartupFeedback::Application.arguments(false, |_| -> anyhow::Result<()> {
        panic!("an ordinary launch must not open an inbox")
    });
    assert!(args.is_empty() && inbox.is_none());
}

#[test]
fn startup_diagnostics_keep_their_stage_and_bound_multibyte_errors() {
    for failure in [
        StartupFailure::Application("configuration".into()),
        StartupFailure::Listener("socket".into()),
        StartupFailure::Controller("worker".into()),
    ] {
        assert_eq!(
            StartupFailure::from_datagram(&failure.datagram()),
            Some(failure)
        );
    }
    let message = "错误".repeat(MAX_FAILURE_BYTES);
    let bytes = StartupFailure::Listener(message.clone()).datagram();
    assert!(bytes.len() <= MAX_FAILURE_BYTES);
    let Some(StartupFailure::Listener(received)) = StartupFailure::from_datagram(&bytes) else {
        panic!("the diagnostic must remain valid UTF-8");
    };
    assert!(message.starts_with(&received));
    assert!(bytes.len() + "错".len() > MAX_FAILURE_BYTES);
    assert_eq!(StartupFailure::from_datagram(&[]), None);
    assert_eq!(StartupFailure::from_datagram(&[u8::MAX]), None);
}

#[test]
fn only_an_exact_launch_request_can_redirect_startup_errors() {
    let flag = FailureEndpoint::new().argument();
    for args in [
        vec![],
        vec![launch::COMPACT_FLAG],
        vec!["--live-share", &flag],
        vec![&flag, "--preview"],
        vec!["--report-startup-failure=../../other"],
    ] {
        let StartupMode::Standard(arguments) =
            launch::inspect(args.into_iter().map(OsString::from))
        else {
            panic!("expected standard launch");
        };
        assert_eq!(
            arguments.reporter(LaunchOrigin::Desktop),
            StartupReporter::Local(LaunchOrigin::Desktop)
        );
    }
}
