use super::{MainError, is_ci_env, live::RunError};
use std::ffi::OsStr;
use windshare_activation::{
    launch::{LaunchKind, LaunchOrigin, StartupReporter},
    macos::bundle::CliLauncher,
};

#[test]
fn failure_dialog_decouples_diagnostic_commands_from_runtime_environment() {
    let desktop = |kind, error| MainError::Run {
        reporter: StartupReporter::Local(LaunchOrigin::Desktop),
        kind,
        error,
    };
    let launch = desktop(
        LaunchKind::UserFacing,
        RunError::Launch("host unavailable".into()),
    );
    assert!(launch.should_show_dialog(false, false));
    assert!(!launch.should_show_dialog(false, true));
    assert_eq!(launch.should_show_dialog(true, false), cfg!(windows));

    let diagnostic = desktop(
        LaunchKind::Diagnostic,
        RunError::Launch("probe failed".into()),
    );
    let shutdown = desktop(
        LaunchKind::UserFacing,
        RunError::Shutdown("cleanup failed".into()),
    );
    for terminal in [false, true] {
        assert!(!diagnostic.should_show_dialog(terminal, false));
        assert!(!shutdown.should_show_dialog(terminal, false));
    }
}

#[test]
fn installed_cli_never_waits_for_a_dialog_on_startup_errors() {
    for reason in [CliLauncher::Wrapper, CliLauncher::ExternalSymlink] {
        let failure = MainError::Run {
            error: RunError::Launch("scope unavailable".into()),
            reporter: StartupReporter::Local(LaunchOrigin::InstalledCli(reason)),
            kind: LaunchKind::UserFacing,
        };
        assert!(!failure.should_show_dialog(false, false));
        assert!(!failure.should_show_dialog(true, false));
    }
}

#[test]
fn ci_env_treats_unset_empty_zero_and_false_as_non_ci() {
    for value in [
        None,
        Some(""),
        Some("   "),
        Some("0"),
        Some("false"),
        Some("FALSE"),
    ] {
        assert!(!is_ci_env(value.map(OsStr::new)));
    }
    for value in ["1", "true", "TRUE", "github-actions"] {
        assert!(is_ci_env(Some(OsStr::new(value))));
    }
}

#[test]
fn pre_handoff_dispatch_failures_suppress_competing_failure_dialogs() {
    let pre_handoff = MainError::PreHandoff("pipe closed before ack".into());
    for (stderr_is_terminal, running_in_ci) in
        [(false, false), (true, false), (false, true), (true, true)]
    {
        assert!(
            !pre_handoff.should_show_dialog(stderr_is_terminal, running_in_ci),
            "pre-handoff errors belong to the invoking shell"
        );
    }
}
