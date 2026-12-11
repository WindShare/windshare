use super::{
    LinuxPresentPlan, WindowProtocol, plan_present, present, wayland_token_outcome, window_protocol,
};
use crate::{ActivationToken, PresentAction, PresentTrigger};
use raw_window_handle::{
    DisplayHandle, HandleError, HasDisplayHandle, HasWindowHandle, RawDisplayHandle,
    RawWindowHandle, WaylandWindowHandle, WindowHandle, XcbDisplayHandle, XcbWindowHandle,
    XlibWindowHandle,
};
use std::{num::NonZeroU32, ptr::NonNull};

struct MockWindow {
    window: Option<RawWindowHandle>,
    display: Option<RawDisplayHandle>,
}

impl HasWindowHandle for MockWindow {
    fn window_handle(&self) -> Result<WindowHandle<'_>, HandleError> {
        let raw = self.window.ok_or(HandleError::Unavailable)?;
        // SAFETY: tests only inspect the enum discriminant and never dereference pointers.
        Ok(unsafe { WindowHandle::borrow_raw(raw) })
    }
}

impl HasDisplayHandle for MockWindow {
    fn display_handle(&self) -> Result<DisplayHandle<'_>, HandleError> {
        let raw = self.display.ok_or(HandleError::Unavailable)?;
        // SAFETY: tests only inspect the enum discriminant and never dereference pointers.
        Ok(unsafe { DisplayHandle::borrow_raw(raw) })
    }
}

#[test]
fn window_protocol_classifies_wayland_x11_and_other_handles() {
    let wayland = RawWindowHandle::Wayland(WaylandWindowHandle::new(NonNull::dangling()));
    let xcb = RawWindowHandle::Xcb(XcbWindowHandle::new(NonZeroU32::MIN));
    let xlib = RawWindowHandle::Xlib(XlibWindowHandle::new(1));

    assert_eq!(window_protocol(Some(wayland)), WindowProtocol::Wayland);
    assert_eq!(window_protocol(Some(xcb)), WindowProtocol::X11);
    assert_eq!(window_protocol(Some(xlib)), WindowProtocol::X11);
    assert_eq!(window_protocol(None), WindowProtocol::Other);
}

#[test]
fn wayland_policy_matrix_covers_all_triggers_and_foreground_states() {
    let token = ActivationToken::parse("tok-wayland").expect("valid token");

    for is_foreground in [false, true] {
        assert_eq!(
            plan_present(
                WindowProtocol::Wayland,
                PresentTrigger::ColdStart,
                is_foreground
            ),
            LinuxPresentPlan::Action(PresentAction::Handled),
            "Wayland cold start must not compete with GPUI startup activation (fg={is_foreground})"
        );
        assert_eq!(
            plan_present(
                WindowProtocol::Wayland,
                PresentTrigger::External(Some(&token)),
                is_foreground
            ),
            LinuxPresentPlan::WaylandToken(&token),
            "Wayland external token must always be submitted (fg={is_foreground})"
        );
    }

    for trigger in [
        PresentTrigger::External(None),
        PresentTrigger::InAppRecovery,
    ] {
        assert_eq!(
            plan_present(WindowProtocol::Wayland, trigger, true),
            LinuxPresentPlan::Action(PresentAction::Handled)
        );
        assert_eq!(
            plan_present(WindowProtocol::Wayland, trigger, false),
            LinuxPresentPlan::Action(PresentAction::FallbackActivate)
        );
    }
}

#[test]
fn wayland_token_outcome_only_falls_back_when_activation_failed_and_background() {
    assert_eq!(wayland_token_outcome(true, false), PresentAction::Handled);
    assert_eq!(wayland_token_outcome(true, true), PresentAction::Handled);
    assert_eq!(wayland_token_outcome(false, true), PresentAction::Handled);
    assert_eq!(
        wayland_token_outcome(false, false),
        PresentAction::FallbackActivate
    );
}

#[test]
fn x11_and_other_policy_matrices_cover_all_triggers_and_foreground_states() {
    let token = ActivationToken::parse("tok-x11").expect("valid token");

    for is_foreground in [false, true] {
        assert_eq!(
            plan_present(
                WindowProtocol::X11,
                PresentTrigger::ColdStart,
                is_foreground
            ),
            LinuxPresentPlan::Action(PresentAction::FallbackActivate),
            "X11 cold start must request _NET_ACTIVE_WINDOW fallback (fg={is_foreground})"
        );
        assert_eq!(
            plan_present(
                WindowProtocol::Other,
                PresentTrigger::ColdStart,
                is_foreground
            ),
            LinuxPresentPlan::Action(PresentAction::Handled),
            "Unknown cold-start handle must stay handled (fg={is_foreground})"
        );
    }

    for protocol in [WindowProtocol::X11, WindowProtocol::Other] {
        for trigger in [
            PresentTrigger::External(Some(&token)),
            PresentTrigger::External(None),
            PresentTrigger::InAppRecovery,
        ] {
            assert_eq!(
                plan_present(protocol, trigger, true),
                LinuxPresentPlan::Action(PresentAction::Handled)
            );
            assert_eq!(
                plan_present(protocol, trigger, false),
                LinuxPresentPlan::Action(PresentAction::FallbackActivate)
            );
        }
    }
}

#[test]
fn present_routes_x11_and_missing_wayland_display_safely() {
    let x11_window = MockWindow {
        window: Some(RawWindowHandle::Xcb(XcbWindowHandle::new(NonZeroU32::MIN))),
        display: Some(RawDisplayHandle::Xcb(XcbDisplayHandle::new(None, 0))),
    };
    assert_eq!(
        present(&x11_window, PresentTrigger::ColdStart, true),
        PresentAction::FallbackActivate
    );
    assert_eq!(
        present(&x11_window, PresentTrigger::InAppRecovery, true),
        PresentAction::Handled
    );
    assert_eq!(
        present(&x11_window, PresentTrigger::InAppRecovery, false),
        PresentAction::FallbackActivate
    );

    let token = ActivationToken::parse("tok-missing-display").expect("valid token");
    let wayland_without_display = MockWindow {
        window: Some(RawWindowHandle::Wayland(WaylandWindowHandle::new(
            NonNull::dangling(),
        ))),
        display: None,
    };
    assert_eq!(
        present(
            &wayland_without_display,
            PresentTrigger::External(Some(&token)),
            true
        ),
        PresentAction::Handled
    );
    assert_eq!(
        present(
            &wayland_without_display,
            PresentTrigger::External(Some(&token)),
            false
        ),
        PresentAction::FallbackActivate
    );
}
