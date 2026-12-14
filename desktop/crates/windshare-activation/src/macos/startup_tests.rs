use super::FailureEndpoint;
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
