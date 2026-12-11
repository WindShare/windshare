use super::{PresentAction, PresentTrigger, default_present_action};
use crate::ActivationToken;

#[test]
fn default_platform_policy_activates_on_cold_start_and_background_triggers() {
    let token = ActivationToken::parse("tok-default").expect("valid token");

    for is_foreground in [false, true] {
        assert_eq!(
            default_present_action(PresentTrigger::ColdStart, is_foreground),
            PresentAction::FallbackActivate
        );
    }

    for trigger in [
        PresentTrigger::External(Some(&token)),
        PresentTrigger::External(None),
        PresentTrigger::InAppRecovery,
    ] {
        assert_eq!(
            default_present_action(trigger, true),
            PresentAction::Handled
        );
        assert_eq!(
            default_present_action(trigger, false),
            PresentAction::FallbackActivate
        );
    }
}

#[test]
fn trigger_and_action_labels_are_stable() {
    let token = ActivationToken::parse("tok-label").expect("valid token");
    assert_eq!(PresentTrigger::ColdStart.label(), "cold_start");
    assert_eq!(
        PresentTrigger::External(Some(&token)).label(),
        "external_with_token"
    );
    assert_eq!(PresentTrigger::External(None).label(), "external");
    assert_eq!(PresentTrigger::InAppRecovery.label(), "in_app_recovery");
    assert_eq!(PresentAction::Handled.label(), "handled");
    assert_eq!(PresentAction::FallbackActivate.label(), "fallback_activate");
}

#[cfg(windows)]
#[test]
fn windows_present_window_never_falls_back_when_handle_is_unavailable() {
    use super::present_window;
    use raw_window_handle::{
        DisplayHandle, HandleError, HasDisplayHandle, HasWindowHandle, WindowHandle,
    };

    struct UnavailableWindow;

    impl HasWindowHandle for UnavailableWindow {
        fn window_handle(&self) -> Result<WindowHandle<'_>, HandleError> {
            Err(HandleError::Unavailable)
        }
    }

    impl HasDisplayHandle for UnavailableWindow {
        fn display_handle(&self) -> Result<DisplayHandle<'_>, HandleError> {
            Err(HandleError::Unavailable)
        }
    }

    let token = ActivationToken::parse("tok-win").expect("valid token");
    for trigger in [
        PresentTrigger::ColdStart,
        PresentTrigger::External(Some(&token)),
        PresentTrigger::External(None),
        PresentTrigger::InAppRecovery,
    ] {
        for is_foreground in [false, true] {
            assert_eq!(
                present_window(&UnavailableWindow, trigger, is_foreground),
                PresentAction::Handled
            );
        }
    }
}
