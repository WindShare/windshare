use objc2_app_kit::{NSAlert, NSAlertStyle, NSApplication, NSApplicationActivationPolicy};
use objc2_foundation::{MainThreadMarker, NSString};

const TITLE: &str = "WindShare";

/// Displays a native modal `NSAlert` for pre-window launch failures on macOS.
pub fn show_failure_before_exit(message: &str) {
    let Some(mtm) = MainThreadMarker::new() else {
        tracing::warn!(
            event = "activation.macos_alert_skipped",
            reason = "not_main_thread"
        );
        return;
    };
    let app = NSApplication::sharedApplication(mtm);
    let _ = app.setActivationPolicy(NSApplicationActivationPolicy::Accessory);
    #[allow(deprecated)]
    app.activateIgnoringOtherApps(true);
    let alert = NSAlert::new(mtm);
    alert.setAlertStyle(NSAlertStyle::Critical);
    alert.setMessageText(&NSString::from_str(TITLE));
    alert.setInformativeText(&NSString::from_str(message));
    let _ = alert.runModal();
}
