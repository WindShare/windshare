#[cfg(feature = "window")]
use crate::ActivationToken;
#[cfg(feature = "window")]
use raw_window_handle::{HasDisplayHandle, HasWindowHandle, RawDisplayHandle, RawWindowHandle};

/// Activates a Wayland toplevel surface using a compositor-issued `XDG_ACTIVATION_TOKEN`.
///
/// Returns `true` when the token was submitted via `xdg-activation-v1`, signaling callers
/// to avoid issuing a competing unprivileged activation request.
#[cfg(feature = "window")]
pub fn present<W: HasWindowHandle + HasDisplayHandle>(
    window: &W,
    activation_token: Option<&ActivationToken>,
) -> bool {
    let Some(token) = activation_token else {
        return false;
    };
    let Ok(RawWindowHandle::Wayland(window_handle)) =
        window.window_handle().map(|handle| handle.as_raw())
    else {
        return false;
    };
    let Ok(RawDisplayHandle::Wayland(display_handle)) =
        window.display_handle().map(|handle| handle.as_raw())
    else {
        return false;
    };
    match wayland_activate(
        display_handle.display.as_ptr(),
        window_handle.surface.as_ptr(),
        token.as_str(),
    ) {
        Ok(activated) => {
            tracing::info!(
                event = "activation.window_presented",
                protocol = "wayland",
                activated
            );
            activated
        }
        Err(error) => {
            tracing::warn!(
                event = "activation.window_present_failed",
                protocol = "wayland",
                %error
            );
            false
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
        protocol::{wl_registry, wl_surface},
    };
    use wayland_protocols::xdg::activation::v1::client::xdg_activation_v1::XdgActivationV1;

    struct RegistryState {
        activation: Option<XdgActivationV1>,
    }

    impl Dispatch<wl_registry::WlRegistry, ()> for RegistryState {
        fn event(
            state: &mut Self,
            registry: &wl_registry::WlRegistry,
            event: wl_registry::Event,
            (): &(),
            _: &Connection,
            qh: &QueueHandle<Self>,
        ) {
            if let wl_registry::Event::Global {
                name,
                interface,
                version,
            } = event
                && interface == XdgActivationV1::interface().name
                && state.activation.is_none()
            {
                state.activation = Some(registry.bind(name, version.min(1), qh, ()));
            }
        }
    }

    impl Dispatch<XdgActivationV1, ()> for RegistryState {
        fn event(
            _: &mut Self,
            _: &XdgActivationV1,
            _: wayland_protocols::xdg::activation::v1::client::xdg_activation_v1::Event,
            (): &(),
            _: &Connection,
            _: &QueueHandle<Self>,
        ) {
        }
    }

    struct CachedActivation {
        display_key: usize,
        connection: Connection,
        activation: Option<XdgActivationV1>,
    }

    // Bind `wl_registry` + `xdg_activation_v1` at most once per foreign `wl_display`:
    // Wayland has no `wl_registry.destroy` request, so re-binding on every warm
    // activation would both block the UI thread in a roundtrip and permanently leak
    // compositor-side registry object IDs. `ManuallyDrop` ensures thread-local teardown
    // after GPUI disconnects its `wl_display` never calls into a freed display pointer.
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
            let mut queue = connection.new_event_queue::<RegistryState>();
            let qh = queue.handle();
            let _registry = connection.display().get_registry(&qh, ());
            let mut state = RegistryState { activation: None };
            queue.roundtrip(&mut state)?;
            *cache = Some(ManuallyDrop::new(CachedActivation {
                display_key,
                connection,
                activation: state.activation.take(),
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
