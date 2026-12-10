use super::{live::RunError, should_show_failure_dialog};
use windshare_activation::launch::FailureSurface;

#[test]
fn failure_dialog_is_restricted_to_graphical_launch_errors() {
    let launch = RunError::Launch("failed to initialize".into());
    let shutdown = RunError::Shutdown("engine cleanup failed".into());

    assert!(should_show_failure_dialog(
        &launch,
        FailureSurface::Graphical,
        false,
        false
    ));
    assert!(!should_show_failure_dialog(
        &launch,
        FailureSurface::TerminalOnly,
        false,
        false
    ));
    assert!(!should_show_failure_dialog(
        &shutdown,
        FailureSurface::Graphical,
        false,
        false
    ));
    assert!(!should_show_failure_dialog(
        &shutdown,
        FailureSurface::TerminalOnly,
        false,
        false
    ));
    #[cfg(not(windows))]
    {
        assert!(!should_show_failure_dialog(
            &launch,
            FailureSurface::Graphical,
            true,
            false
        ));
        assert!(!should_show_failure_dialog(
            &launch,
            FailureSurface::Graphical,
            false,
            true
        ));
    }
}
