//! Minimal C ABI bindings for `libnautilus-extension-4` and `GLib`/`GObject`/GIO/GDK4.
//!
//! Symbols are resolved dynamically from Nautilus's already-loaded libraries via
//! `dlsym(RTLD_DEFAULT, ...)` so compiling `windshare-shell` on headless or non-GNOME
//! Linux hosts requires no `libnautilus-extension-dev` or GTK4 development headers.

use std::{
    ffi::{CStr, c_char, c_int, c_uint, c_ulong, c_void},
    sync::OnceLock,
};

pub type GType = usize;
pub type GTypeFlags = c_uint;
pub type GConnectFlags = c_uint;
pub type GPid = c_int;
pub type GBoolean = c_int;
pub type GChildWatchFunc = unsafe extern "C" fn(GPid, c_int, *mut c_void);

#[repr(C)]
pub struct GTypeModule {
    _opaque: [u8; 0],
}

#[repr(C)]
pub struct NautilusMenuProvider {
    _opaque: [u8; 0],
}

#[repr(C)]
pub struct NautilusMenuItem {
    _opaque: [u8; 0],
}

#[repr(C)]
pub struct NautilusFileInfo {
    _opaque: [u8; 0],
}

#[repr(C)]
pub struct GFile {
    _opaque: [u8; 0],
}

#[repr(C)]
pub struct GdkDisplay {
    _opaque: [u8; 0],
}

#[repr(C)]
pub struct GAppLaunchContext {
    _opaque: [u8; 0],
}

#[repr(C)]
pub struct GAppInfo {
    _opaque: [u8; 0],
}

#[repr(C)]
pub struct GList {
    pub data: *mut c_void,
    pub next: *mut Self,
    pub prev: *mut Self,
}

#[repr(C)]
pub struct GTypeQuery {
    pub type_: GType,
    pub type_name: *const c_char,
    pub class_size: u32,
    pub instance_size: u32,
}

#[repr(C)]
pub struct GTypeInfo {
    pub class_size: u16,
    pub base_init: Option<unsafe extern "C" fn(*mut c_void)>,
    pub base_finalize: Option<unsafe extern "C" fn(*mut c_void)>,
    pub class_init: Option<unsafe extern "C" fn(*mut c_void, *mut c_void)>,
    pub class_finalize: Option<unsafe extern "C" fn(*mut c_void, *mut c_void)>,
    pub class_data: *const c_void,
    pub instance_size: u16,
    pub n_preallocs: u16,
    pub instance_init: Option<unsafe extern "C" fn(*mut c_void, *mut c_void)>,
    pub value_table: *const c_void,
}

#[repr(C)]
pub struct GInterfaceInfo {
    pub init: Option<unsafe extern "C" fn(*mut c_void, *mut c_void)>,
    pub finalize: Option<unsafe extern "C" fn(*mut c_void, *mut c_void)>,
    pub data: *mut c_void,
}

#[repr(C)]
pub struct GTypeInterface {
    pub g_type: GType,
    pub g_instance_type: GType,
}

#[repr(C)]
pub struct NautilusMenuProviderInterface {
    pub g_iface: GTypeInterface,
    pub get_file_items:
        Option<unsafe extern "C" fn(*mut NautilusMenuProvider, *mut GList) -> *mut GList>,
    pub get_background_items: Option<
        unsafe extern "C" fn(*mut NautilusMenuProvider, *mut NautilusFileInfo) -> *mut GList,
    >,
}

pub type GCallback = unsafe extern "C" fn();
pub type GClosureNotify = unsafe extern "C" fn(*mut c_void, *mut c_void);

pub struct GObjectSymbols {
    pub object_get_type: unsafe extern "C" fn() -> GType,
    pub type_query: unsafe extern "C" fn(GType, *mut GTypeQuery),
    pub type_module_register_type: unsafe extern "C" fn(
        *mut GTypeModule,
        GType,
        *const c_char,
        *const GTypeInfo,
        GTypeFlags,
    ) -> GType,
    pub type_module_add_interface:
        unsafe extern "C" fn(*mut GTypeModule, GType, GType, *const GInterfaceInfo),
    pub signal_connect_data: unsafe extern "C" fn(
        *mut c_void,
        *const c_char,
        GCallback,
        *mut c_void,
        Option<GClosureNotify>,
        GConnectFlags,
    ) -> c_ulong,
    pub list_append: unsafe extern "C" fn(*mut GList, *mut c_void) -> *mut GList,
    pub free: unsafe extern "C" fn(*mut c_void),
    pub object_unref: unsafe extern "C" fn(*mut c_void),
    pub file_is_native: unsafe extern "C" fn(*mut GFile) -> GBoolean,
    pub file_get_path: unsafe extern "C" fn(*mut GFile) -> *mut c_char,
    pub filename_from_uri:
        Option<unsafe extern "C" fn(*const c_char, *mut *mut c_char, *mut c_void) -> *mut c_char>,
}

pub struct NautilusSymbols {
    pub menu_provider_get_type: unsafe extern "C" fn() -> GType,
    pub menu_item_new: unsafe extern "C" fn(
        *const c_char,
        *const c_char,
        *const c_char,
        *const c_char,
    ) -> *mut NautilusMenuItem,
    pub file_info_list_copy: unsafe extern "C" fn(*mut GList) -> *mut GList,
    pub file_info_list_free: unsafe extern "C" fn(*mut GList),
    pub file_info_get_location: unsafe extern "C" fn(*mut NautilusFileInfo) -> *mut GFile,
    pub file_info_get_activation_uri:
        Option<unsafe extern "C" fn(*mut NautilusFileInfo) -> *mut c_char>,
}

pub struct GtkLaunchSymbols {
    pub g_type_name_from_instance: Option<unsafe extern "C" fn(*mut c_void) -> *const c_char>,
    pub gdk_display_get_default: Option<unsafe extern "C" fn() -> *mut GdkDisplay>,
    pub gdk_display_get_app_launch_context:
        Option<unsafe extern "C" fn(*mut GdkDisplay) -> *mut GAppLaunchContext>,
    pub g_app_launch_context_get_startup_notify_id: Option<
        unsafe extern "C" fn(*mut GAppLaunchContext, *mut GAppInfo, *mut GList) -> *mut c_char,
    >,
    pub g_desktop_app_info_new: Option<unsafe extern "C" fn(*const c_char) -> *mut GAppInfo>,
}

pub struct ChildWatchSymbols {
    pub child_watch_add: unsafe extern "C" fn(GPid, GChildWatchFunc, *mut c_void) -> c_uint,
    pub source_remove: unsafe extern "C" fn(c_uint) -> GBoolean,
}

pub struct Symbols {
    pub gobject: GObjectSymbols,
    pub nautilus: NautilusSymbols,
    pub launch: GtkLaunchSymbols,
    pub watch: Option<ChildWatchSymbols>,
}

// SAFETY: Every field is a plain C function pointer resolved from process-global shared libraries.
unsafe impl Sync for Symbols {}
// SAFETY: Function pointers have no thread affinity.
unsafe impl Send for Symbols {}

static SYMBOLS: OnceLock<Option<Symbols>> = OnceLock::new();

pub fn symbols() -> Option<&'static Symbols> {
    SYMBOLS.get_or_init(resolve_symbols).as_ref()
}

macro_rules! load_sym {
    ($name:literal, $ty:ty) => {{
        let raw = dlsym_raw($name);
        if raw.is_null() {
            None
        } else {
            // SAFETY: `$name` is a verified C ABI symbol in the Nautilus/GLib/GDK4 process image.
            Some(unsafe { std::mem::transmute::<*mut c_void, $ty>(raw) })
        }
    }};
}

fn resolve_symbols() -> Option<Symbols> {
    Some(Symbols {
        gobject: resolve_gobject_symbols()?,
        nautilus: resolve_nautilus_symbols()?,
        launch: resolve_launch_symbols(),
        watch: resolve_child_watch_symbols(),
    })
}

fn resolve_gobject_symbols() -> Option<GObjectSymbols> {
    Some(GObjectSymbols {
        object_get_type: load_sym!(c"g_object_get_type", unsafe extern "C" fn() -> GType)?,
        type_query: load_sym!(
            c"g_type_query",
            unsafe extern "C" fn(GType, *mut GTypeQuery)
        )?,
        type_module_register_type: load_sym!(
            c"g_type_module_register_type",
            unsafe extern "C" fn(
                *mut GTypeModule,
                GType,
                *const c_char,
                *const GTypeInfo,
                GTypeFlags,
            ) -> GType
        )?,
        type_module_add_interface: load_sym!(
            c"g_type_module_add_interface",
            unsafe extern "C" fn(*mut GTypeModule, GType, GType, *const GInterfaceInfo)
        )?,
        signal_connect_data: load_sym!(
            c"g_signal_connect_data",
            unsafe extern "C" fn(
                *mut c_void,
                *const c_char,
                GCallback,
                *mut c_void,
                Option<GClosureNotify>,
                GConnectFlags,
            ) -> c_ulong
        )?,
        list_append: load_sym!(
            c"g_list_append",
            unsafe extern "C" fn(*mut GList, *mut c_void) -> *mut GList
        )?,
        free: load_sym!(c"g_free", unsafe extern "C" fn(*mut c_void))?,
        object_unref: load_sym!(c"g_object_unref", unsafe extern "C" fn(*mut c_void))?,
        file_is_native: load_sym!(
            c"g_file_is_native",
            unsafe extern "C" fn(*mut GFile) -> GBoolean
        )?,
        file_get_path: load_sym!(
            c"g_file_get_path",
            unsafe extern "C" fn(*mut GFile) -> *mut c_char
        )?,
        filename_from_uri: load_sym!(
            c"g_filename_from_uri",
            unsafe extern "C" fn(*const c_char, *mut *mut c_char, *mut c_void) -> *mut c_char
        ),
    })
}

fn resolve_nautilus_symbols() -> Option<NautilusSymbols> {
    Some(NautilusSymbols {
        menu_provider_get_type: load_sym!(
            c"nautilus_menu_provider_get_type",
            unsafe extern "C" fn() -> GType
        )?,
        menu_item_new: load_sym!(
            c"nautilus_menu_item_new",
            unsafe extern "C" fn(
                *const c_char,
                *const c_char,
                *const c_char,
                *const c_char,
            ) -> *mut NautilusMenuItem
        )?,
        file_info_list_copy: load_sym!(
            c"nautilus_file_info_list_copy",
            unsafe extern "C" fn(*mut GList) -> *mut GList
        )?,
        file_info_list_free: load_sym!(
            c"nautilus_file_info_list_free",
            unsafe extern "C" fn(*mut GList)
        )?,
        file_info_get_location: load_sym!(
            c"nautilus_file_info_get_location",
            unsafe extern "C" fn(*mut NautilusFileInfo) -> *mut GFile
        )?,
        file_info_get_activation_uri: load_sym!(
            c"nautilus_file_info_get_activation_uri",
            unsafe extern "C" fn(*mut NautilusFileInfo) -> *mut c_char
        ),
    })
}

fn resolve_launch_symbols() -> GtkLaunchSymbols {
    GtkLaunchSymbols {
        g_type_name_from_instance: load_sym!(
            c"g_type_name_from_instance",
            unsafe extern "C" fn(*mut c_void) -> *const c_char
        ),
        gdk_display_get_default: load_sym!(
            c"gdk_display_get_default",
            unsafe extern "C" fn() -> *mut GdkDisplay
        ),
        gdk_display_get_app_launch_context: load_sym!(
            c"gdk_display_get_app_launch_context",
            unsafe extern "C" fn(*mut GdkDisplay) -> *mut GAppLaunchContext
        ),
        g_app_launch_context_get_startup_notify_id: load_sym!(
            c"g_app_launch_context_get_startup_notify_id",
            unsafe extern "C" fn(*mut GAppLaunchContext, *mut GAppInfo, *mut GList) -> *mut c_char
        ),
        g_desktop_app_info_new: load_sym!(
            c"g_desktop_app_info_new",
            unsafe extern "C" fn(*const c_char) -> *mut GAppInfo
        ),
    }
}

fn resolve_child_watch_symbols() -> Option<ChildWatchSymbols> {
    // A callback into the extension is only safe if shutdown can detach it.
    Some(ChildWatchSymbols {
        child_watch_add: load_sym!(
            c"g_child_watch_add",
            unsafe extern "C" fn(GPid, GChildWatchFunc, *mut c_void) -> c_uint
        )?,
        source_remove: load_sym!(c"g_source_remove", unsafe extern "C" fn(c_uint) -> GBoolean)?,
    })
}

fn dlsym_raw(name: &CStr) -> *mut c_void {
    // SAFETY: `RTLD_DEFAULT` searches the global symbol table; `name` is NUL-terminated.
    unsafe { libc::dlsym(libc::RTLD_DEFAULT, name.as_ptr()) }
}

pub const fn module_list_types_count(registered: GType) -> c_int {
    if registered == 0 { 0 } else { 1 }
}
