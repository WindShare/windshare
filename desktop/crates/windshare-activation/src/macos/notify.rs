use objc2_app_kit::{NSAlert, NSAlertStyle, NSApplication, NSApplicationActivationPolicy};
use objc2_core_foundation::{CFString, CFUserNotification, kCFUserNotificationCautionAlertLevel};
use objc2_foundation::{MainThreadMarker, NSString};

const TITLE: &str = "WindShare";

/// A Dock badge stays on the retiring instance without activating a window
/// or requesting notification permission.
pub fn set_handoff_badge(waiting: bool) {
    let Some(main) = MainThreadMarker::new() else {
        return;
    };
    let tile = NSApplication::sharedApplication(main).dockTile();
    let label = waiting.then(|| NSString::from_str("…"));
    tile.setBadgeLabel(label.as_deref());
}

/// The retiring owner cannot wait for a modal alert or request notification
/// permission. Core Foundation returns immediately and dismisses the notice.
pub fn report_handoff_failure(message: &str) {
    const NOTICE_SECONDS: f64 = 8.0;
    let status = CFUserNotification::display_notice(
        NOTICE_SECONDS,
        kCFUserNotificationCautionAlertLevel,
        None,
        None,
        None,
        Some(&CFString::from_str(TITLE)),
        Some(&CFString::from_str(message)),
        None,
    );
    if status != 0 {
        tracing::warn!(
            event = "activation.macos_handoff_notice_failed",
            session = std::process::id(),
            status
        );
    }
}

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
