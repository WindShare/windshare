#[cfg(feature = "window")]
use crate::{ActivationToken, PresentAction, PresentTrigger};
#[cfg(feature = "window")]
use raw_window_handle::{HasDisplayHandle, HasWindowHandle, RawDisplayHandle, RawWindowHandle};

#[cfg(feature = "window")]
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum WindowProtocol {
    Wayland,
    X11,
    Other,
}

#[cfg(feature = "window")]
impl WindowProtocol {
    const fn label(self) -> &'static str {
        match self {
            Self::Wayland => "wayland",
            Self::X11 => "x11",
            Self::Other => "other",
        }
    }
}

#[cfg(feature = "window")]
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum LinuxPresentPlan<'a> {
    WaylandToken(&'a ActivationToken),
    Action(PresentAction),
}

#[cfg(feature = "window")]
const fn window_protocol(handle: Option<RawWindowHandle>) -> WindowProtocol {
    match handle {
        Some(RawWindowHandle::Wayland(_)) => WindowProtocol::Wayland,
        Some(RawWindowHandle::Xlib(_) | RawWindowHandle::Xcb(_)) => WindowProtocol::X11,
        _ => WindowProtocol::Other,
    }
}

#[cfg(feature = "window")]
const fn fallback_if_background(is_foreground: bool) -> PresentAction {
    if is_foreground {
        PresentAction::Handled
    } else {
        PresentAction::FallbackActivate
    }
}

#[cfg(feature = "window")]
const fn plan_present(
    protocol: WindowProtocol,
    trigger: PresentTrigger<'_>,
    is_foreground: bool,
) -> LinuxPresentPlan<'_> {
    match (protocol, trigger) {
        // GPUI already consumes the startup `XDG_ACTIVATION_TOKEN` when creating
        // the initial Wayland toplevel; an extra unprivileged activation would
        // compete with startup focus or flash the taskbar.
        (WindowProtocol::Wayland | WindowProtocol::Other, PresentTrigger::ColdStart) => {
            LinuxPresentPlan::Action(PresentAction::Handled)
        }
        // Always consume compositor-issued tokens even if already focused so
        // Wayland desktops end their launch feedback.
        (WindowProtocol::Wayland, PresentTrigger::External(Some(token))) => {
            LinuxPresentPlan::WaylandToken(token)
        }
        // X11 maps the initial window without startup-notification focus transfer;
        // send `_NET_ACTIVE_WINDOW` via GPUI on cold start to bring it forward.
        (WindowProtocol::X11, PresentTrigger::ColdStart) => {
            LinuxPresentPlan::Action(PresentAction::FallbackActivate)
        }
        (
            WindowProtocol::Wayland | WindowProtocol::X11 | WindowProtocol::Other,
            PresentTrigger::External(_) | PresentTrigger::InAppRecovery,
        ) => LinuxPresentPlan::Action(fallback_if_background(is_foreground)),
    }
}

#[cfg(feature = "window")]
const fn wayland_token_outcome(activated: bool, is_foreground: bool) -> PresentAction {
    if activated {
        PresentAction::Handled
    } else {
        fallback_if_background(is_foreground)
    }
}

/// Presents a Linux window according to whether it runs under Wayland or X11.
#[cfg(feature = "window")]
pub fn present<W: HasWindowHandle + HasDisplayHandle>(
    window: &W,
    trigger: PresentTrigger<'_>,
    is_foreground: bool,
) -> PresentAction {
    let raw_window = window.window_handle().ok().map(|handle| handle.as_raw());
    let protocol = window_protocol(raw_window);
    match plan_present(protocol, trigger, is_foreground) {
        LinuxPresentPlan::Action(action) => {
            tracing::debug!(
                event = "activation.window_present_policy",
                protocol = protocol.label(),
                trigger = trigger.label(),
                is_foreground,
                action = action.label()
            );
            action
        }
        LinuxPresentPlan::WaylandToken(token) => {
            present_wayland_token(window, raw_window, trigger, token, is_foreground)
        }
    }
}

#[cfg(feature = "window")]
fn present_wayland_token<W: HasDisplayHandle>(
    window: &W,
    raw_window: Option<RawWindowHandle>,
    trigger: PresentTrigger<'_>,
    token: &ActivationToken,
    is_foreground: bool,
) -> PresentAction {
    let Some(RawWindowHandle::Wayland(window_handle)) = raw_window else {
        return wayland_token_outcome(false, is_foreground);
    };
    let Ok(RawDisplayHandle::Wayland(display_handle)) =
        window.display_handle().map(|handle| handle.as_raw())
    else {
        tracing::warn!(
            event = "activation.window_present_unavailable",
            protocol = "wayland",
            trigger = trigger.label(),
            reason = "missing_wayland_display_handle"
        );
        return wayland_token_outcome(false, is_foreground);
    };
    match wayland_activate(
        display_handle.display.as_ptr(),
        window_handle.surface.as_ptr(),
        token.as_str(),
    ) {
        Ok(activated) => {
            let action = wayland_token_outcome(activated, is_foreground);
            tracing::info!(
                event = "activation.window_presented",
                protocol = "wayland",
                trigger = trigger.label(),
                activated,
                action = action.label()
            );
            action
        }
        Err(error) => {
            let action = wayland_token_outcome(false, is_foreground);
            tracing::warn!(
                event = "activation.window_present_failed",
                protocol = "wayland",
                trigger = trigger.label(),
                action = action.label(),
                %error
            );
            action
        }
    }
}

#[cfg(feature = "window")]
fn wayland_activate(
    display: *mut std::ffi::c_void,
    surface: *mut std::ffi::c_void,
    token: &str,
) -> anyhow::Result<bool> {
    use std::{cell::RefCell, mem::ManuallyDrop};
    use wayland_backend::sys::client::{Backend, ObjectId};
    use wayland_client::{
        Connection, Dispatch, Proxy, QueueHandle,
        globals::{GlobalListContents, registry_queue_init},
        protocol::{wl_registry, wl_surface},
    };
    use wayland_protocols::xdg::activation::v1::client::xdg_activation_v1::XdgActivationV1;

    struct ActivationDiscovery;

    impl Dispatch<wl_registry::WlRegistry, GlobalListContents> for ActivationDiscovery {
        fn event(
            _: &mut Self,
            _: &wl_registry::WlRegistry,
            _: wl_registry::Event,
            _: &GlobalListContents,
            _: &Connection,
            _: &QueueHandle<Self>,
        ) {
            // Discovery only uses the initial snapshot, never later global changes.
        }
    }

    wayland_client::delegate_noop!(ActivationDiscovery: XdgActivationV1);

    fn discover_activation(connection: &Connection) -> anyhow::Result<Option<XdgActivationV1>> {
        let (globals, queue) = registry_queue_init::<ActivationDiscovery>(connection)?;
        let activation = globals
            .bind::<XdgActivationV1, _, _>(&queue.handle(), 1..=1, ())
            .ok();

        // The cached foreign backend outlives this queue. Without wl_fixes the server
        // keeps the registry, so retire its local proxy to discard future hotplug events.
        let registry = globals.registry().clone();
        globals.destroy();
        let used_wl_fixes = !registry.is_alive();
        if !used_wl_fixes {
            connection.backend().destroy_object(&registry.id())?;
        }
        tracing::debug!(
            event = "activation.wayland_discovery_complete",
            session = std::process::id(),
            available = activation.is_some(),
            used_wl_fixes,
        );
        Ok(activation)
    }

    struct CachedActivation {
        display_key: usize,
        connection: Connection,
        activation: Option<XdgActivationV1>,
    }

    // Cache both presence and absence per display to avoid another UI-thread roundtrip
    // and another server-side registry on older compositors. GPUI may disconnect the
    // display before thread-local teardown, so the borrowed backend must not drop then.
    thread_local! {
        static CACHE: RefCell<Option<ManuallyDrop<CachedActivation>>> = const { RefCell::new(None) };
    }

    let display_key = display as usize;
    CACHE.with(|slot| {
        let mut cache = slot.borrow_mut();
        let needs_bind = cache
            .as_ref()
            .is_none_or(|entry| entry.display_key != display_key);
        if needs_bind {
            // SAFETY: `display` is a live `wl_display` borrowed from the GPUI window;
            // `from_foreign_display` creates an independent event queue and does not
            // disconnect the display.
            let backend = unsafe { Backend::from_foreign_display(display.cast()) };
            let connection = Connection::from_backend(backend);
            let activation = discover_activation(&connection)?;
            *cache = Some(ManuallyDrop::new(CachedActivation {
                display_key,
                connection,
                activation,
            }));
        }
        let Some(entry) = cache.as_ref() else {
            return Ok(false);
        };
        let Some(activation) = entry.activation.as_ref() else {
            return Ok(false);
        };
        // SAFETY: `surface` is a live `wl_surface` proxy belonging to `display`;
        // `ObjectId::from_ptr` checks its runtime Wayland interface class before wrapping.
        let surface_id =
            unsafe { ObjectId::from_ptr(wl_surface::WlSurface::interface(), surface.cast()) }?;
        let wl_surface = wl_surface::WlSurface::from_id(&entry.connection, surface_id)?;
        activation.activate(token.to_owned(), &wl_surface);
        entry.connection.flush()?;
        Ok(true)
    })
}

#[cfg(all(test, feature = "window"))]
#[path = "window_tests.rs"]
mod tests;
