//! GNOME Files / Nautilus 43+ (`libnautilus-extension-4`) native context menu extension.

mod command;
mod ffi;

#[cfg(test)]
#[path = "mod_tests.rs"]
mod tests;

use ffi::{
    GCallback, GInterfaceInfo, GList, GPid, GType, GTypeInfo, GTypeModule, GTypeQuery,
    NautilusFileInfo, NautilusMenuItem, NautilusMenuProvider, NautilusMenuProviderInterface,
    Symbols, symbols,
};
use std::{
    ffi::{CStr, CString, OsString, c_char, c_int, c_uint, c_void},
    os::unix::ffi::OsStringExt,
    panic::{AssertUnwindSafe, catch_unwind},
    path::PathBuf,
    process::Child,
    sync::{
        Mutex,
        atomic::{AtomicUsize, Ordering},
    },
    thread::JoinHandle,
};
use windshare_activation::{ActivationToken, InstallChannel, MAX_SELECTED_ROOTS};

static REGISTERED_TYPE: AtomicUsize = AtomicUsize::new(0);
static TYPE_LIST: [AtomicUsize; 1] = [AtomicUsize::new(0)];
static DISPATCH_WORKERS: Mutex<Vec<JoinHandle<()>>> = Mutex::new(Vec::new());
static DIALOG_WATCHES: Mutex<Vec<(GPid, c_uint)>> = Mutex::new(Vec::new());

/// # Safety
/// Called by Nautilus's `GModule` loader with a live `GTypeModule` pointer.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn nautilus_module_initialize(module: *mut GTypeModule) {
    let _ = catch_unwind(AssertUnwindSafe(|| {
        if module.is_null() {
            return;
        }
        let Some(syms) = symbols() else {
            return;
        };
        // SAFETY: `syms` holds verified GLib/GObject/Nautilus functions and `module` is live.
        let provider_type = unsafe { register_provider(module, syms) };
        REGISTERED_TYPE.store(provider_type, Ordering::Release);
        TYPE_LIST[0].store(provider_type, Ordering::Release);
    }));
}

/// # Safety
/// Called by Nautilus when unloading the extension module.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn nautilus_module_shutdown() {
    let _ = catch_unwind(|| {
        // Wait for any in-flight short-lived dispatch handoffs so Nautilus never
        // unmaps this shared object while a worker thread is still executing inside it.
        if let Ok(mut workers) = DISPATCH_WORKERS.lock() {
            for handle in workers.drain(..) {
                let _ = handle.join();
            }
        }
        detach_dialog_watches();
    });
}

/// # Safety
/// Called by Nautilus after `nautilus_module_initialize` with valid out-pointers.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn nautilus_module_list_types(
    types: *mut *const GType,
    num_types: *mut c_int,
) {
    let _ = catch_unwind(AssertUnwindSafe(|| {
        if types.is_null() || num_types.is_null() {
            return;
        }
        let registered = REGISTERED_TYPE.load(Ordering::Acquire);
        // SAFETY: `TYPE_LIST` has static lifetime and `AtomicUsize` has identical layout to `GType`.
        unsafe {
            *types = TYPE_LIST.as_ptr().cast::<GType>();
            *num_types = ffi::module_list_types_count(registered);
        }
    }));
}

unsafe fn register_provider(module: *mut GTypeModule, syms: &Symbols) -> GType {
    // SAFETY: Querying `GObject`'s runtime class/instance sizes avoids hardcoding GLib layouts.
    let object_type = unsafe { (syms.gobject.object_get_type)() };
    let mut query = GTypeQuery {
        type_: 0,
        type_name: std::ptr::null(),
        class_size: 0,
        instance_size: 0,
    };
    // SAFETY: `query` is a valid writable `GTypeQuery`.
    unsafe { (syms.gobject.type_query)(object_type, &raw mut query) };
    let Ok(class_size) = u16::try_from(query.class_size) else {
        return 0;
    };
    let Ok(instance_size) = u16::try_from(query.instance_size) else {
        return 0;
    };
    let info = GTypeInfo {
        class_size,
        base_init: None,
        base_finalize: None,
        class_init: None,
        class_finalize: None,
        class_data: std::ptr::null(),
        instance_size,
        n_preallocs: 0,
        instance_init: None,
        value_table: std::ptr::null(),
    };
    let type_name = command::provider_type_name(InstallChannel::current());
    // SAFETY: `module`, `type_name`, and `info` are valid for type registration.
    let provider_type = unsafe {
        (syms.gobject.type_module_register_type)(
            module,
            object_type,
            type_name.as_ptr(),
            &raw const info,
            0,
        )
    };
    if provider_type == 0 {
        return 0;
    }
    let interface_info = GInterfaceInfo {
        init: Some(menu_provider_iface_init),
        finalize: None,
        data: std::ptr::null_mut(),
    };
    // SAFETY: Registers `NautilusMenuProvider` on the newly created GType.
    unsafe {
        let iface_type = (syms.nautilus.menu_provider_get_type)();
        (syms.gobject.type_module_add_interface)(
            module,
            provider_type,
            iface_type,
            &raw const interface_info,
        );
    }
    provider_type
}

unsafe extern "C" fn menu_provider_iface_init(iface: *mut c_void, _iface_data: *mut c_void) {
    let _ = catch_unwind(AssertUnwindSafe(|| {
        if iface.is_null() {
            return;
        }
        // SAFETY: GObject passes a live `NautilusMenuProviderInterface` during interface initialization.
        let iface = unsafe { &mut *iface.cast::<NautilusMenuProviderInterface>() };
        iface.get_file_items = Some(get_file_items);
        iface.get_background_items = None;
    }));
}

unsafe extern "C" fn get_file_items(
    _provider: *mut NautilusMenuProvider,
    files: *mut GList,
) -> *mut GList {
    catch_unwind(AssertUnwindSafe(|| {
        if files.is_null() {
            return std::ptr::null_mut();
        }
        let Some(syms) = symbols() else {
            return std::ptr::null_mut();
        };
        let channel = InstallChannel::current();
        // SAFETY: Every pointer is NUL-terminated static text; `files` is a valid `GList` from Nautilus.
        unsafe {
            let item = (syms.nautilus.menu_item_new)(
                command::menu_item_name(channel).as_ptr(),
                command::localized_label(channel).as_ptr(),
                c"".as_ptr(),
                command::icon_name(channel).as_ptr(),
            );
            if item.is_null() {
                return std::ptr::null_mut();
            }
            let selection = (syms.nautilus.file_info_list_copy)(files);
            // SAFETY: `on_activate` has the exact `void (*)(NautilusMenuItem*, gpointer)` signature
            // expected by `NautilusMenuItem::activate`.
            let callback: GCallback = std::mem::transmute::<
                unsafe extern "C" fn(*mut NautilusMenuItem, *mut c_void),
                GCallback,
            >(on_activate);
            (syms.gobject.signal_connect_data)(
                item.cast(),
                c"activate".as_ptr(),
                callback,
                selection.cast(),
                Some(free_selection),
                0,
            );
            (syms.gobject.list_append)(std::ptr::null_mut(), item.cast())
        }
    }))
    .unwrap_or(std::ptr::null_mut())
}

unsafe extern "C" fn free_selection(data: *mut c_void, _closure: *mut c_void) {
    let _ = catch_unwind(AssertUnwindSafe(|| {
        if data.is_null() {
            return;
        }
        if let Some(syms) = symbols() {
            // SAFETY: `data` was created by `nautilus_file_info_list_copy` in `get_file_items`.
            unsafe { (syms.nautilus.file_info_list_free)(data.cast::<GList>()) };
        }
    }));
}

unsafe extern "C" fn on_activate(_item: *mut NautilusMenuItem, data: *mut c_void) {
    let _ = catch_unwind(AssertUnwindSafe(|| {
        let Some(syms) = symbols() else {
            return;
        };
        // Resolve and validate local paths before requesting a compositor activation
        // token so invalid selections never start a dangling launch notification.
        // SAFETY: `data` is the `GList` of `NautilusFileInfo` owned by the signal closure.
        let roots = match unsafe { collect_local_paths(syms, data.cast::<GList>()) } {
            Ok(roots) => roots,
            Err(error) => {
                show_failure_dialog(&format!(
                    "{error:#}\nPlease select local files or folders and try again."
                ));
                return;
            }
        };
        let activation_token = acquire_wayland_activation_token(syms);
        spawn_dispatch_worker(roots, activation_token);
    }));
}

fn spawn_dispatch_worker(roots: Vec<PathBuf>, activation_token: Option<ActivationToken>) {
    // Offload socket creation and dispatcher receipt off Nautilus's GTK4 main thread
    // so slow cold disk I/O or a missing binary never freezes the file manager UI.
    match std::thread::Builder::new()
        .name("windshare-nautilus-dispatch".into())
        .spawn(move || command::invoke_selection(roots, activation_token))
    {
        Ok(handle) => {
            if let Ok(mut workers) = DISPATCH_WORKERS.lock() {
                workers.retain(|worker| !worker.is_finished());
                workers.push(handle);
            }
        }
        Err(error) => {
            show_failure_dialog(&format!(
                "Could not start WindShare selection handoff: {error}"
            ));
        }
    }
}

/// Spawns a failure dialog via `posix_spawn` and registers `GLib`'s main loop to reap
/// the child asynchronously so Nautilus neither calls `fork()` nor accumulates zombies.
pub(super) fn show_failure_dialog(message: &str) {
    let Some(child) = windshare_activation::linux::notify::spawn_failure_dialog(message) else {
        return;
    };
    reap_dialog_child_async(child);
}

fn reap_dialog_child_async(mut child: Child) {
    if let Some(child_watch_add) = symbols().and_then(|syms| syms.watch.child_watch_add)
        && let Ok(pid) = GPid::try_from(child.id())
        && let Ok(mut watches) = DIALOG_WATCHES.lock()
    {
        // SAFETY: `pid` is an un-reaped direct child spawned by `Command::spawn`,
        // `on_dialog_child_exited` matches `GChildWatchFunc`, and holding
        // `DIALOG_WATCHES` across registration ensures the main-loop callback cannot
        // observe `pid` before its source ID is recorded.
        let source_id =
            unsafe { child_watch_add(pid, on_dialog_child_exited, std::ptr::null_mut()) };
        if source_id != 0 {
            watches.push((pid, source_id));
            return;
        }
    }
    // Fallback when GLib child-watch symbols are unavailable (only outside Nautilus):
    // reap in a background thread so the caller still returns without blocking or zombies.
    let _ = std::thread::Builder::new()
        .name("windshare-dialog-reap".into())
        .spawn(move || {
            let _ = child.wait();
        });
}

unsafe extern "C" fn on_dialog_child_exited(
    pid: GPid,
    _wait_status: c_int,
    _user_data: *mut c_void,
) {
    let _ = catch_unwind(|| {
        // GLib already reaped `pid` before invoking this one-shot callback and
        // automatically detaches the source; `g_spawn_close_pid` is a no-op on Unix.
        if let Ok(mut watches) = DIALOG_WATCHES.lock()
            && let Some(index) = watches
                .iter()
                .position(|&(watched_pid, _)| watched_pid == pid)
        {
            watches.swap_remove(index);
        }
    });
}

fn detach_dialog_watches() {
    let pending: Vec<c_uint> = DIALOG_WATCHES
        .lock()
        .map_or_default(|mut watches| watches.drain(..).map(|(_, source_id)| source_id).collect());
    if pending.is_empty() {
        return;
    }
    if let Some(source_remove) = symbols().and_then(|syms| syms.watch.source_remove) {
        for source_id in pending {
            // SAFETY: Each `source_id` was registered via `g_child_watch_add` and has
            // not fired yet; detaching prevents callbacks after module shutdown.
            unsafe { source_remove(source_id) };
        }
    }
}

unsafe fn collect_local_paths(
    syms: &Symbols,
    mut cursor: *mut GList,
) -> anyhow::Result<Vec<PathBuf>> {
    let mut roots = Vec::new();
    while !cursor.is_null() {
        anyhow::ensure!(
            roots.len() < MAX_SELECTED_ROOTS,
            "Select between 1 and {MAX_SELECTED_ROOTS} items"
        );
        // SAFETY: `cursor` is a valid node in Nautilus's `GList`.
        let node = unsafe { &*cursor };
        cursor = node.next;
        if node.data.is_null() {
            anyhow::bail!("A selected item could not be resolved to a local path");
        }
        let file = node.data.cast::<NautilusFileInfo>();
        // SAFETY: `file` is a live `NautilusFileInfo*` element from Nautilus's `GList`.
        let path = unsafe {
            resolve_location_local_path(syms, file)
                .or_else(|| resolve_activation_local_path(syms, file))
        };
        let path = path.ok_or_else(|| {
            anyhow::anyhow!("One or more selected items are not local files or folders")
        })?;
        roots.push(path);
    }
    anyhow::ensure!(!roots.is_empty(), "No selection was supplied");
    Ok(roots)
}

unsafe fn resolve_location_local_path(
    syms: &Symbols,
    file: *mut NautilusFileInfo,
) -> Option<PathBuf> {
    // SAFETY: `file` is a valid `NautilusFileInfo*`; returned `GFile` is unreffed below.
    let location = unsafe { (syms.nautilus.file_info_get_location)(file) };
    if location.is_null() {
        return None;
    }
    // SAFETY: `location` is a live `GFile*`; `raw` is owned by the caller when non-null.
    let raw = unsafe { (syms.gobject.file_get_path)(location) };
    // SAFETY: Release the `GFile` reference obtained from `nautilus_file_info_get_location`.
    unsafe { (syms.gobject.object_unref)(location.cast()) };
    if raw.is_null() {
        None
    } else {
        // SAFETY: `raw` is a non-null NUL-terminated path allocated by GLib.
        unsafe { take_owned_path(syms.gobject.free, raw) }
    }
}

/// Resolves virtual views such as GNOME Files Recent (`recent:///`) whose `GFile`
/// location has no direct local path but whose activation URI targets a local `file://`
/// resource. Uses `g_filename_from_uri` instead of `g_file_new_for_uri` so remote
/// activation URIs never resolve through `GVfs` FUSE mounts.
unsafe fn resolve_activation_local_path(
    syms: &Symbols,
    file: *mut NautilusFileInfo,
) -> Option<PathBuf> {
    let get_activation_uri = syms.nautilus.file_info_get_activation_uri?;
    let filename_from_uri = syms.gobject.filename_from_uri?;
    // SAFETY: `file` is a valid `NautilusFileInfo*`; returned URI is owned and freed below.
    let raw_uri = unsafe { get_activation_uri(file) };
    if raw_uri.is_null() {
        return None;
    }
    let mut raw_hostname: *mut c_char = std::ptr::null_mut();
    // SAFETY: `raw_uri` is a NUL-terminated URI string; `raw_hostname` receives an optional
    // GLib-allocated hostname string and `error` is nullable.
    let raw_path =
        unsafe { filename_from_uri(raw_uri, &raw mut raw_hostname, std::ptr::null_mut()) };
    // SAFETY: `raw_uri` was allocated by Nautilus/GLib.
    unsafe { (syms.gobject.free)(raw_uri.cast()) };
    let is_local_host = if raw_hostname.is_null() {
        true
    } else {
        // SAFETY: `raw_hostname` is a NUL-terminated string allocated by `g_filename_from_uri`.
        let host = unsafe { CStr::from_ptr(raw_hostname) }.to_bytes();
        let local = is_local_file_uri_host(host);
        // SAFETY: `raw_hostname` was allocated by GLib.
        unsafe { (syms.gobject.free)(raw_hostname.cast()) };
        local
    };
    if raw_path.is_null() {
        return None;
    }
    if !is_local_host {
        // SAFETY: Reject non-local `file://other-host/...` URIs without leaking the path buffer.
        unsafe { (syms.gobject.free)(raw_path.cast()) };
        return None;
    }
    // SAFETY: `raw_path` is a non-null NUL-terminated path allocated by GLib.
    unsafe { take_owned_path(syms.gobject.free, raw_path) }
}

unsafe fn take_owned_path(
    free: unsafe extern "C" fn(*mut c_void),
    raw: *mut c_char,
) -> Option<PathBuf> {
    // SAFETY: `raw` is a valid NUL-terminated byte string allocated by GLib.
    let bytes = unsafe { CStr::from_ptr(raw) }.to_bytes().to_vec();
    // SAFETY: `raw` was allocated by GLib and is freed exactly once here.
    unsafe { free(raw.cast()) };
    (!bytes.is_empty()).then(|| PathBuf::from(OsString::from_vec(bytes)))
}

const fn is_local_file_uri_host(host: &[u8]) -> bool {
    host.is_empty() || host.eq_ignore_ascii_case(b"localhost")
}

fn acquire_wayland_activation_token(syms: &Symbols) -> Option<ActivationToken> {
    let get_display = syms.launch.gdk_display_get_default?;
    let get_context = syms.launch.gdk_display_get_app_launch_context?;
    let get_startup_id = syms.launch.g_app_launch_context_get_startup_notify_id?;
    // SAFETY: Called on Nautilus's GTK4 main thread during a user menu activation.
    unsafe {
        let display = get_display();
        if display.is_null() || !is_wayland_display(syms, display) {
            // Only Wayland displays issue `xdg-activation-v1` tokens here. Calling
            // `get_startup_notify_id` on X11 produces a `DESKTOP_STARTUP_ID` that
            // would leave GNOME Shell's launch spinner running until timeout.
            return None;
        }
        let context = get_context(display);
        if context.is_null() {
            return None;
        }
        let desktop_id = format!("{}.desktop", InstallChannel::current().desktop_app_id());
        let app_info = syms.launch.g_desktop_app_info_new.and_then(|new_info| {
            let name = CString::new(desktop_id).ok()?;
            let ptr = new_info(name.as_ptr());
            (!ptr.is_null()).then_some(ptr)
        });
        let raw_token = get_startup_id(
            context,
            app_info.unwrap_or(std::ptr::null_mut()),
            std::ptr::null_mut(),
        );
        if let Some(info) = app_info {
            (syms.gobject.object_unref)(info.cast());
        }
        (syms.gobject.object_unref)(context.cast());
        if raw_token.is_null() {
            return None;
        }
        let token = CStr::from_ptr(raw_token).to_str().ok().map(str::to_owned);
        (syms.gobject.free)(raw_token.cast());
        token.and_then(ActivationToken::parse)
    }
}

unsafe fn is_wayland_display(syms: &Symbols, display: *mut ffi::GdkDisplay) -> bool {
    if let Some(type_name_fn) = syms.launch.g_type_name_from_instance {
        // SAFETY: `display` is a live `GdkDisplay` GObject instance.
        let raw = unsafe { type_name_fn(display.cast()) };
        if !raw.is_null() {
            // SAFETY: `g_type_name_from_instance` returns static NUL-terminated ASCII.
            return unsafe { CStr::from_ptr(raw) }.to_bytes() == b"GdkWaylandDisplay";
        }
    }
    std::env::var_os("WAYLAND_DISPLAY").is_some_and(|value| !value.is_empty())
}
