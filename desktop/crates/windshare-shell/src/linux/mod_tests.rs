use super::{collect_local_paths, ffi};
use std::{
    cell::Cell,
    ffi::{CStr, CString, c_char, c_ulong, c_void},
    path::PathBuf,
    ptr,
};

thread_local! {
    static LIVE_STRINGS: Cell<usize> = const { Cell::new(0) };
    static LIVE_GFILES: Cell<usize> = const { Cell::new(0) };
    static GET_PATH_CALLS: Cell<usize> = const { Cell::new(0) };
}

struct FakeFile {
    is_native: bool,
    location_path: Option<CString>,
    activation_uri: Option<CString>,
    activation_calls: Cell<usize>,
}

struct FakeGFile {
    is_native: bool,
    path: Option<CString>,
}

fn alloc_glib_string(bytes: &[u8]) -> *mut c_char {
    LIVE_STRINGS.with(|count| count.set(count.get() + 1));
    CString::new(bytes).unwrap().into_raw()
}

unsafe extern "C" fn stub_object_get_type() -> ffi::GType {
    unreachable!("unused in collect_local_paths tests")
}

unsafe extern "C" fn stub_type_query(_: ffi::GType, _: *mut ffi::GTypeQuery) {
    unreachable!("unused in collect_local_paths tests")
}

unsafe extern "C" fn stub_type_module_register_type(
    _: *mut ffi::GTypeModule,
    _: ffi::GType,
    _: *const c_char,
    _: *const ffi::GTypeInfo,
    _: ffi::GTypeFlags,
) -> ffi::GType {
    unreachable!("unused in collect_local_paths tests")
}

unsafe extern "C" fn stub_type_module_add_interface(
    _: *mut ffi::GTypeModule,
    _: ffi::GType,
    _: ffi::GType,
    _: *const ffi::GInterfaceInfo,
) {
    unreachable!("unused in collect_local_paths tests")
}

unsafe extern "C" fn stub_signal_connect_data(
    _: *mut c_void,
    _: *const c_char,
    _: ffi::GCallback,
    _: *mut c_void,
    _: Option<ffi::GClosureNotify>,
    _: ffi::GConnectFlags,
) -> c_ulong {
    unreachable!("unused in collect_local_paths tests")
}

unsafe extern "C" fn stub_list_append(_: *mut ffi::GList, _: *mut c_void) -> *mut ffi::GList {
    unreachable!("unused in collect_local_paths tests")
}

unsafe extern "C" fn stub_menu_item_new(
    _: *const c_char,
    _: *const c_char,
    _: *const c_char,
    _: *const c_char,
) -> *mut ffi::NautilusMenuItem {
    unreachable!("unused in collect_local_paths tests")
}

unsafe extern "C" fn stub_file_info_list_copy(_: *mut ffi::GList) -> *mut ffi::GList {
    unreachable!("unused in collect_local_paths tests")
}

unsafe extern "C" fn stub_file_info_list_free(_: *mut ffi::GList) {
    unreachable!("unused in collect_local_paths tests")
}

unsafe extern "C" fn fake_free(ptr: *mut c_void) {
    assert!(!ptr.is_null(), "fake_free called with null pointer");
    LIVE_STRINGS.with(|count| {
        let current = count.get();
        assert!(current > 0, "fake_free called more times than allocated");
        count.set(current - 1);
    });
    // SAFETY: `ptr` was allocated via `alloc_glib_string` using `CString::into_raw`.
    drop(unsafe { CString::from_raw(ptr.cast::<c_char>()) });
}

unsafe extern "C" fn fake_object_unref(ptr: *mut c_void) {
    assert!(!ptr.is_null(), "fake_object_unref called with null pointer");
    LIVE_GFILES.with(|count| {
        let current = count.get();
        assert!(
            current > 0,
            "fake_object_unref called more times than allocated"
        );
        count.set(current - 1);
    });
    // SAFETY: `ptr` was allocated via `Box::into_raw` in `fake_file_info_get_location`.
    drop(unsafe { Box::from_raw(ptr.cast::<FakeGFile>()) });
}

unsafe extern "C" fn fake_file_info_get_location(
    file: *mut ffi::NautilusFileInfo,
) -> *mut ffi::GFile {
    // SAFETY: Tests populate `GList::data` with live `FakeFile` pointers.
    let fake = unsafe { &*file.cast::<FakeFile>() };
    LIVE_GFILES.with(|count| count.set(count.get() + 1));
    Box::into_raw(Box::new(FakeGFile {
        is_native: fake.is_native,
        path: fake.location_path.clone(),
    }))
    .cast::<ffi::GFile>()
}

unsafe extern "C" fn fake_file_is_native(location: *mut ffi::GFile) -> ffi::GBoolean {
    // SAFETY: `location` was created by `fake_file_info_get_location`.
    let gfile = unsafe { &*location.cast::<FakeGFile>() };
    ffi::GBoolean::from(gfile.is_native)
}

unsafe extern "C" fn fake_file_get_path(location: *mut ffi::GFile) -> *mut c_char {
    GET_PATH_CALLS.with(|count| count.set(count.get() + 1));
    // SAFETY: `location` was created by `fake_file_info_get_location`.
    let gfile = unsafe { &*location.cast::<FakeGFile>() };
    gfile
        .path
        .as_ref()
        .map_or(ptr::null_mut(), |path| alloc_glib_string(path.as_bytes()))
}

unsafe extern "C" fn fake_file_info_get_activation_uri(
    file: *mut ffi::NautilusFileInfo,
) -> *mut c_char {
    // SAFETY: Tests populate `GList::data` with live `FakeFile` pointers.
    let fake = unsafe { &*file.cast::<FakeFile>() };
    fake.activation_calls.set(fake.activation_calls.get() + 1);
    fake.activation_uri
        .as_ref()
        .map_or(ptr::null_mut(), |uri| alloc_glib_string(uri.as_bytes()))
}

unsafe extern "C" fn fake_filename_from_uri(
    uri: *const c_char,
    hostname: *mut *mut c_char,
    _error: *mut c_void,
) -> *mut c_char {
    if !hostname.is_null() {
        // SAFETY: Caller passed a writable out-pointer for the optional hostname.
        unsafe { *hostname = ptr::null_mut() };
    }
    if uri.is_null() {
        return ptr::null_mut();
    }
    // SAFETY: `uri` is a NUL-terminated string allocated by `fake_file_info_get_activation_uri`.
    let raw = unsafe { CStr::from_ptr(uri) }.to_bytes();
    let Some(rest) = raw.strip_prefix(b"file://") else {
        return ptr::null_mut();
    };
    let Some(slash) = rest.iter().position(|&byte| byte == b'/') else {
        return ptr::null_mut();
    };
    let (host, path) = rest.split_at(slash);
    if !host.is_empty() && !hostname.is_null() {
        // SAFETY: Caller passed a writable out-pointer and frees the returned string.
        unsafe { *hostname = alloc_glib_string(host) };
    }
    alloc_glib_string(path)
}

fn fake_symbols(with_activation_fallback: bool) -> ffi::Symbols {
    ffi::Symbols {
        gobject: ffi::GObjectSymbols {
            object_get_type: stub_object_get_type,
            type_query: stub_type_query,
            type_module_register_type: stub_type_module_register_type,
            type_module_add_interface: stub_type_module_add_interface,
            signal_connect_data: stub_signal_connect_data,
            list_append: stub_list_append,
            free: fake_free,
            object_unref: fake_object_unref,
            file_is_native: fake_file_is_native,
            file_get_path: fake_file_get_path,
            filename_from_uri: with_activation_fallback
                .then_some(fake_filename_from_uri as unsafe extern "C" fn(_, _, _) -> _),
        },
        nautilus: ffi::NautilusSymbols {
            menu_provider_get_type: stub_object_get_type,
            menu_item_new: stub_menu_item_new,
            file_info_list_copy: stub_file_info_list_copy,
            file_info_list_free: stub_file_info_list_free,
            file_info_get_location: fake_file_info_get_location,
            file_info_get_activation_uri: with_activation_fallback
                .then_some(fake_file_info_get_activation_uri as unsafe extern "C" fn(_) -> _),
        },
        launch: ffi::GtkLaunchSymbols {
            g_type_name_from_instance: None,
            gdk_display_get_default: None,
            gdk_display_get_app_launch_context: None,
            g_app_launch_context_get_startup_notify_id: None,
            g_desktop_app_info_new: None,
        },
        watch: None,
    }
}

fn run_collect(syms: &ffi::Symbols, files: &mut [FakeFile]) -> anyhow::Result<Vec<PathBuf>> {
    LIVE_STRINGS.with(|count| count.set(0));
    LIVE_GFILES.with(|count| count.set(0));
    GET_PATH_CALLS.with(|count| count.set(0));
    let mut nodes: Vec<ffi::GList> = files
        .iter_mut()
        .map(|file| ffi::GList {
            data: ptr::from_mut(file).cast::<c_void>(),
            next: ptr::null_mut(),
            prev: ptr::null_mut(),
        })
        .collect();
    for idx in 0..nodes.len() {
        if idx + 1 < nodes.len() {
            nodes[idx].next = ptr::from_mut(&mut nodes[idx + 1]);
        }
        if idx > 0 {
            nodes[idx].prev = ptr::from_mut(&mut nodes[idx - 1]);
        }
    }
    let head = nodes.first_mut().map_or(ptr::null_mut(), ptr::from_mut);
    // SAFETY: `nodes` forms a valid linked `GList` whose `data` entries are live `FakeFile`s.
    let result = unsafe { collect_local_paths(syms, head) };
    assert_eq!(LIVE_STRINGS.with(Cell::get), 0, "leaked GLib string buffer");
    assert_eq!(LIVE_GFILES.with(Cell::get), 0, "leaked GFile reference");
    result
}

fn native_file(location_path: Option<&str>, activation_uri: Option<&str>) -> FakeFile {
    FakeFile {
        is_native: true,
        location_path: location_path.map(|value| CString::new(value).unwrap()),
        activation_uri: activation_uri.map(|value| CString::new(value).unwrap()),
        activation_calls: Cell::new(0),
    }
}

fn non_native_file(location_path: Option<&str>, activation_uri: Option<&str>) -> FakeFile {
    FakeFile {
        is_native: false,
        location_path: location_path.map(|value| CString::new(value).unwrap()),
        activation_uri: activation_uri.map(|value| CString::new(value).unwrap()),
        activation_calls: Cell::new(0),
    }
}

#[test]
fn collect_local_paths_prefers_direct_native_location_without_calling_activation_uri() {
    let syms = fake_symbols(true);
    let mut files = [
        native_file(
            Some("/home/alice/Desktop/app.desktop"),
            Some("file:///usr/bin/should-not-be-used"),
        ),
        native_file(Some("/mnt/nas/movie.mkv"), None),
    ];

    let roots = run_collect(&syms, &mut files).unwrap();
    assert_eq!(
        roots,
        vec![
            PathBuf::from("/home/alice/Desktop/app.desktop"),
            PathBuf::from("/mnt/nas/movie.mkv"),
        ]
    );
    assert_eq!(GET_PATH_CALLS.with(Cell::get), 2);
    assert_eq!(files[0].activation_calls.get(), 0);
    assert_eq!(files[1].activation_calls.get(), 0);
}

#[test]
fn collect_local_paths_falls_back_to_local_activation_uri_for_recent_items() {
    let syms = fake_symbols(true);
    let mut files = [
        non_native_file(None, Some("file:///home/alice/report.pdf")),
        non_native_file(None, Some("file://localhost/home/alice/notes.txt")),
        non_native_file(
            Some("/run/user/1000/gvfs/synthetic/ignored"),
            Some("file:///home/alice/summary.md"),
        ),
    ];

    let roots = run_collect(&syms, &mut files).unwrap();
    assert_eq!(
        roots,
        vec![
            PathBuf::from("/home/alice/report.pdf"),
            PathBuf::from("/home/alice/notes.txt"),
            PathBuf::from("/home/alice/summary.md"),
        ]
    );
    assert_eq!(GET_PATH_CALLS.with(Cell::get), 0);
    assert_eq!(files[0].activation_calls.get(), 1);
    assert_eq!(files[1].activation_calls.get(), 1);
    assert_eq!(files[2].activation_calls.get(), 1);
}

#[test]
fn collect_local_paths_rejects_non_native_gvfs_fuse_paths_without_calling_get_path() {
    let syms = fake_symbols(true);
    for (fuse_path, activation_uri) in [
        (
            "/run/user/1000/gvfs/smb-share:server=nas,share=videos/movie.mp4",
            Some("smb://nas/videos/movie.mp4"),
        ),
        (
            "/run/user/1000/gvfs/sftp:host=files.example/home/alice/doc.pdf",
            Some("sftp://files.example/home/alice/doc.pdf"),
        ),
        (
            "/run/user/1000/gvfs/mtp:host=Pixel_8/Internal/photo.jpg",
            Some("mtp://Pixel_8/Internal/photo.jpg"),
        ),
        (
            "/run/user/1000/gvfs/google-drive:host=example.com,user=alice/deck.pdf",
            None,
        ),
    ] {
        let mut files = [non_native_file(Some(fuse_path), activation_uri)];
        let error = run_collect(&syms, &mut files).unwrap_err();
        assert!(
            error.to_string().contains("not local files or folders"),
            "unexpected error for {fuse_path}: {error:#}"
        );
        assert_eq!(GET_PATH_CALLS.with(Cell::get), 0);
    }
}

#[test]
fn collect_local_paths_rejects_mixed_native_and_gvfs_selection_as_a_whole() {
    let syms = fake_symbols(true);
    let mut files = [
        native_file(Some("/home/alice/report.pdf"), None),
        non_native_file(
            Some("/run/user/1000/gvfs/smb-share:server=nas,share=media/clip.mp4"),
            Some("smb://nas/media/clip.mp4"),
        ),
    ];

    let error = run_collect(&syms, &mut files).unwrap_err();
    assert!(
        error.to_string().contains("not local files or folders"),
        "unexpected error: {error:#}"
    );
    assert_eq!(GET_PATH_CALLS.with(Cell::get), 1);
}

#[test]
fn collect_local_paths_rejects_remote_schemes_and_remote_file_uri_hosts_without_leaks() {
    let syms = fake_symbols(true);
    for uri in [
        "sftp://files.example/share/doc.pdf",
        "recent:///synthetic-id",
        "trash:///deleted.txt",
        "file://remote-host/etc/passwd",
    ] {
        let mut files = [non_native_file(None, Some(uri))];
        let error = run_collect(&syms, &mut files).unwrap_err();
        assert!(
            error.to_string().contains("not local files or folders"),
            "unexpected error for {uri}: {error:#}"
        );
        assert_eq!(GET_PATH_CALLS.with(Cell::get), 0);
    }
}

#[test]
fn collect_local_paths_degrades_gracefully_when_optional_fallback_symbols_are_absent() {
    let syms = fake_symbols(false);
    let mut local = [native_file(Some("/tmp/local.txt"), None)];
    assert_eq!(
        run_collect(&syms, &mut local).unwrap(),
        vec![PathBuf::from("/tmp/local.txt")]
    );
    assert_eq!(GET_PATH_CALLS.with(Cell::get), 1);

    let mut recent = [non_native_file(None, Some("file:///tmp/recent.txt"))];
    assert!(run_collect(&syms, &mut recent).is_err());
    assert_eq!(GET_PATH_CALLS.with(Cell::get), 0);

    let mut gvfs = [non_native_file(
        Some("/run/user/1000/gvfs/smb-share:server=nas,share=media/clip.mp4"),
        None,
    )];
    assert!(run_collect(&syms, &mut gvfs).is_err());
    assert_eq!(GET_PATH_CALLS.with(Cell::get), 0);
}
