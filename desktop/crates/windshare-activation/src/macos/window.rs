use crate::platform::{PresentAction, PresentTrigger, default_present_action};
use objc2_app_kit::NSView;
use objc2_foundation::MainThreadMarker;
use raw_window_handle::{HasDisplayHandle, HasWindowHandle, RawWindowHandle};

/// Restores a miniaturized macOS window before delegating activation to GPUI.
pub fn present<W: HasWindowHandle + HasDisplayHandle>(
    window: &W,
    trigger: PresentTrigger<'_>,
    is_foreground: bool,
) -> PresentAction {
    let mut deminiaturized = false;
    if MainThreadMarker::new().is_some()
        && let Ok(handle) = window.window_handle()
        && let RawWindowHandle::AppKit(appkit) = handle.as_raw()
    {
        // SAFETY: `RawWindowHandle::AppKit::ns_view` points to a live `NSView` owned by
        // `window`, and `MainThreadMarker::new().is_some()` confirmed we are on the AppKit
        // main thread.
        let ns_view = unsafe { &*appkit.ns_view.as_ptr().cast::<NSView>() };
        if let Some(ns_window) = ns_view.window()
            && ns_window.isMiniaturized()
        {
            ns_window.deminiaturize(None);
            deminiaturized = true;
        }
    }
    let action = if deminiaturized {
        PresentAction::FallbackActivate
    } else {
        default_present_action(trigger, is_foreground)
    };
    tracing::debug!(
        event = "activation.window_present_policy",
        platform = "macos",
        trigger = trigger.label(),
        is_foreground,
        deminiaturized,
        action = action.label()
    );
    action
}
