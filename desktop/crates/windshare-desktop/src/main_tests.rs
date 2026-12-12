use super::{
    FailureDialogContext, MainError, is_ci_env, live::RunError, should_show_failure_dialog,
};
use std::ffi::OsStr;
use windshare_activation::launch::LaunchKind;

#[test]
fn failure_dialog_decouples_diagnostic_commands_from_runtime_environment() {
    let launch = RunError::Launch("failed to initialize".into());
    let shutdown = RunError::Shutdown("engine cleanup failed".into());
    let user_facing = FailureDialogContext {
        kind: LaunchKind::UserFacing,
        stderr_is_terminal: false,
        running_in_ci: false,
    };

    assert!(should_show_failure_dialog(&launch, user_facing));
    assert!(!should_show_failure_dialog(
        &RunError::CliHandoff("app exited".into()),
        user_facing
    ));
    assert!(!should_show_failure_dialog(
        &launch,
        FailureDialogContext {
            kind: LaunchKind::Diagnostic,
            ..user_facing
        }
    ));
    assert!(!should_show_failure_dialog(
        &launch,
        FailureDialogContext {
            running_in_ci: true,
            ..user_facing
        }
    ));
    assert!(!should_show_failure_dialog(&shutdown, user_facing));
    assert!(!should_show_failure_dialog(
        &shutdown,
        FailureDialogContext {
            kind: LaunchKind::Diagnostic,
            ..user_facing
        }
    ));

    let terminal = FailureDialogContext {
        stderr_is_terminal: true,
        ..user_facing
    };
    #[cfg(windows)]
    assert!(should_show_failure_dialog(&launch, terminal));
    #[cfg(not(windows))]
    assert!(!should_show_failure_dialog(&launch, terminal));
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

    let owned_launch = MainError::Owned {
        error: RunError::Launch("host start failed".into()),
        kind: LaunchKind::UserFacing,
    };
    assert!(owned_launch.should_show_dialog(false, false));
    assert!(!owned_launch.should_show_dialog(false, true));
}
