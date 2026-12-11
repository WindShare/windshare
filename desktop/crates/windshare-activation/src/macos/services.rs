use crate::MAX_SELECTED_ROOTS;
use objc2::{ClassType, DefinedClass, MainThreadOnly, define_class, msg_send, rc::Retained};
use objc2_app_kit::{
    NSApplication, NSApplicationActivationPolicy, NSEventMask, NSPasteboard,
    NSPasteboardTypeFileURL,
};
use objc2_foundation::{
    MainThreadMarker, NSDate, NSDefaultRunLoopMode, NSObject, NSObjectProtocol, NSString, NSURL,
};
use std::{
    cell::Cell,
    ffi::{CStr, OsStr, OsString},
    os::unix::ffi::OsStringExt,
    path::{Path, PathBuf},
    rc::Rc,
    time::{Duration, Instant},
};

pub(crate) const EMPTY_SELECTION_ERROR: &str =
    "No local files or folders were received. Please select local files or folders and try again.";
pub(crate) const NON_LOCAL_ERROR: &str = "One or more selected items are not local files or folders. Please select local files or folders and try again.";
pub(crate) const TOO_MANY_ITEMS_ERROR: &str =
    "Too many selected paths; share their containing folder instead";

const RELAY_POLL_SLICE: Duration = Duration::from_millis(20);

type ServiceHandler = Box<dyn Fn(Vec<PathBuf>) -> Result<(), String>>;

struct ServicesIvars {
    handler: ServiceHandler,
    dispatched: Rc<Cell<bool>>,
}

define_class!(
    // SAFETY: `NSObject` has no subclassing requirements and `ServicesProvider`
    // relies on automatic ivar drop without a custom `Drop` impl.
    #[unsafe(super(NSObject))]
    #[thread_kind = MainThreadOnly]
    #[ivars = ServicesIvars]
    struct ServicesProvider;

    unsafe impl NSObjectProtocol for ServicesProvider {}

    impl ServicesProvider {
        /// Objective-C Services target matching `NSMessage = shareSelection` in `Info.plist`.
        ///
        /// # Safety
        /// Invoked by `AppKit` on the main thread with a valid `NSPasteboard` and optional
        /// autoreleased `NSString **` out-parameter.
        #[unsafe(method(shareSelection:userData:error:))]
        unsafe fn share_selection(
            &self,
            pasteboard: &NSPasteboard,
            _user_data: Option<&NSString>,
            error_out: *mut *mut NSString,
        ) {
            self.ivars().dispatched.set(true);
            match extract_pasteboard_file_paths(pasteboard)
                .and_then(|roots| (self.ivars().handler)(roots))
            {
                Ok(()) => {
                    tracing::info!(event = "activation.macos_service_accepted");
                }
                Err(message) => {
                    tracing::warn!(
                        event = "activation.macos_service_rejected",
                        reason = %message
                    );
                    if !error_out.is_null() {
                        let ns_error = NSString::from_str(&message);
                        // SAFETY: `error_out` is a non-null `NSString **` provided by AppKit's
                        // Services dispatch; returning an autoreleased pointer matches Cocoa's
                        // Services error out-parameter contract.
                        unsafe {
                            *error_out = Retained::autorelease_ptr(ns_error);
                        }
                    }
                }
            }
        }
    }
);

impl ServicesProvider {
    fn new(
        handler: ServiceHandler,
        dispatched: Rc<Cell<bool>>,
        mtm: MainThreadMarker,
    ) -> Retained<Self> {
        let this = Self::alloc(mtm).set_ivars(ServicesIvars {
            handler,
            dispatched,
        });
        // SAFETY: `NSObject`'s `init` is its designated initializer.
        unsafe { msg_send![super(this), init] }
    }
}

/// Keeps the registered `NSApplication.servicesProvider` alive for the desktop run loop.
pub struct ServicesRegistration {
    _provider: Retained<ServicesProvider>,
    mtm: MainThreadMarker,
}

impl Drop for ServicesRegistration {
    fn drop(&mut self) {
        let app = NSApplication::sharedApplication(self.mtm);
        // SAFETY: Clearing the services provider before dropping the provider instance
        // prevents AppKit from dispatching to a deallocated object during shutdown.
        unsafe {
            app.setServicesProvider(None);
        }
    }
}

/// Registers the macOS Services provider (`NSMessage = shareSelection`) on `NSApplication`.
///
/// Returns `None` if invoked off the `AppKit` main thread.
pub fn install<F>(handler: F) -> Option<ServicesRegistration>
where
    F: Fn(Vec<PathBuf>) -> Result<(), String> + 'static,
{
    let mtm = MainThreadMarker::new()?;
    let app = NSApplication::sharedApplication(mtm);
    let registration = install_on_app(&app, mtm, Box::new(handler), Rc::new(Cell::new(false)));
    tracing::info!(event = "activation.macos_services_installed");
    Some(registration)
}

fn install_on_app(
    app: &NSApplication,
    mtm: MainThreadMarker,
    handler: ServiceHandler,
    dispatched: Rc<Cell<bool>>,
) -> ServicesRegistration {
    let provider = ServicesProvider::new(handler, dispatched, mtm);
    // SAFETY: `ServicesRegistration` retains `provider` for as long as it remains installed
    // on `NSApplication`, and clears `servicesProvider` in `Drop`.
    unsafe {
        app.setServicesProvider(Some(provider.as_super().as_super()));
    }
    ServicesRegistration {
        _provider: provider,
        mtm,
    }
}

/// Result of pumping `AppKit` briefly on a secondary `.app` launch to catch a pending
/// `NSServices` dispatch before falling back to forwarding `Activation::ShowWindow`.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum ServiceRelayOutcome {
    /// A macOS Services invocation arrived and was either forwarded or rejected to `pbs`.
    Handled,
    /// No macOS Services invocation arrived before the relay timeout elapsed.
    NoService,
}

/// Briefly pumps a headless (`Accessory`) `NSApplication` loop on a secondary `.app`
/// launch so `pbs`-delivered `NSServices` selections are forwarded to the already-running
/// owner instead of being dropped when pre-GUI single-instance election loses.
pub fn relay_pending_service<F>(timeout: Duration, handler: F) -> ServiceRelayOutcome
where
    F: Fn(Vec<PathBuf>) -> Result<(), String> + 'static,
{
    let Some(mtm) = MainThreadMarker::new() else {
        tracing::warn!(
            event = "activation.macos_service_relay_skipped",
            reason = "not_main_thread"
        );
        return ServiceRelayOutcome::NoService;
    };
    let started = Instant::now();
    let app = NSApplication::sharedApplication(mtm);
    let _ = app.setActivationPolicy(NSApplicationActivationPolicy::Accessory);
    let dispatched = Rc::new(Cell::new(false));
    let registration = install_on_app(&app, mtm, Box::new(handler), dispatched.clone());
    app.finishLaunching();

    let deadline = started + timeout;
    while !dispatched.get() {
        let Some(remaining) = deadline.checked_duration_since(Instant::now()) else {
            break;
        };
        let slice = remaining.min(RELAY_POLL_SLICE);
        let expiration = NSDate::dateWithTimeIntervalSinceNow(slice.as_secs_f64());
        // SAFETY: `NSDefaultRunLoopMode` is an immutable Foundation static constant.
        let mode = unsafe { NSDefaultRunLoopMode };
        if let Some(event) = app.nextEventMatchingMask_untilDate_inMode_dequeue(
            NSEventMask::Any,
            Some(&expiration),
            mode,
            true,
        ) {
            app.sendEvent(&event);
        }
    }
    drop(registration);

    let outcome = if dispatched.get() {
        ServiceRelayOutcome::Handled
    } else {
        ServiceRelayOutcome::NoService
    };
    tracing::info!(
        event = "activation.macos_service_relay_finished",
        handled = outcome == ServiceRelayOutcome::Handled,
        elapsed_ms = started.elapsed().as_millis()
    );
    outcome
}

/// Reports whether `executable` resides at `<Bundle>.app/Contents/MacOS/<exe>`.
pub fn is_app_bundle_executable(executable: &Path) -> bool {
    let Some(macos_dir) = executable.parent() else {
        return false;
    };
    if macos_dir.file_name() != Some(OsStr::new("MacOS")) {
        return false;
    }
    let Some(contents_dir) = macos_dir.parent() else {
        return false;
    };
    if contents_dir.file_name() != Some(OsStr::new("Contents")) {
        return false;
    }
    contents_dir
        .parent()
        .and_then(Path::extension)
        .and_then(OsStr::to_str)
        .is_some_and(|ext| ext.eq_ignore_ascii_case("app"))
}

/// Extracts and validates local filesystem paths from an `AppKit` Services `NSPasteboard`.
///
/// Rejects remote hosts, query/fragment components, unresolvable `file:///.file/id=...`
/// references, and parent-directory traversal while resolving valid file-reference URLs
/// via `NSURL::filePathURL` and preserving raw POSIX bytes via `fileSystemRepresentation`.
/// Cloud placeholder detection remains the responsibility of Go `osfs`.
///
/// # Errors
/// Returns a user-facing error when the pasteboard is empty, exceeds
/// [`crate::MAX_SELECTED_ROOTS`], or contains any non-local or malformed file URL.
pub(crate) fn extract_pasteboard_file_paths(
    pasteboard: &NSPasteboard,
) -> Result<Vec<PathBuf>, String> {
    let Some(items) = pasteboard.pasteboardItems() else {
        return Err(EMPTY_SELECTION_ERROR.into());
    };
    let count = items.count();
    if count == 0 {
        return Err(EMPTY_SELECTION_ERROR.into());
    }
    if count > MAX_SELECTED_ROOTS {
        return Err(TOO_MANY_ITEMS_ERROR.into());
    }
    // SAFETY: `NSPasteboardTypeFileURL` is an immutable AppKit static constant.
    let file_url_type = unsafe { NSPasteboardTypeFileURL };
    let mut roots = Vec::with_capacity(count);
    for item in &items {
        let Some(raw_url) = item.stringForType(file_url_type) else {
            return Err(NON_LOCAL_ERROR.into());
        };
        roots.push(resolve_nsurl_path(&raw_url)?);
    }
    Ok(roots)
}

fn resolve_nsurl_path(raw_url: &NSString) -> Result<PathBuf, String> {
    let url = NSURL::URLWithString(raw_url).ok_or_else(|| NON_LOCAL_ERROR.to_owned())?;
    if !url.isFileURL() {
        return Err(NON_LOCAL_ERROR.into());
    }
    if let Some(host) = url.host() {
        let host = host.to_string();
        if !host.is_empty() && !host.eq_ignore_ascii_case("localhost") {
            return Err(NON_LOCAL_ERROR.into());
        }
    }
    if url.query().is_some() || url.fragment().is_some() {
        return Err(NON_LOCAL_ERROR.into());
    }
    // Resolve Finder `file:///.file/id=...` file-reference URLs to canonical path URLs,
    // failing closed when a file-reference URL no longer resolves to a real path.
    let path_url = if url.isFileReferenceURL() {
        url.filePathURL()
            .ok_or_else(|| NON_LOCAL_ERROR.to_owned())?
    } else {
        if raw_url_has_parent_traversal(&raw_url.to_string()) {
            return Err(NON_LOCAL_ERROR.into());
        }
        url
    };
    if !path_url.isFileURL() || path_url.isFileReferenceURL() {
        return Err(NON_LOCAL_ERROR.into());
    }
    let repr = path_url.fileSystemRepresentation();
    // SAFETY: `NSURL::fileSystemRepresentation` returns a valid NUL-terminated C string
    // whose lifetime is tied to the autorelease pool / `path_url` for the duration of this copy.
    let mut bytes = unsafe { CStr::from_ptr(repr.as_ptr().cast_const()) }
        .to_bytes()
        .to_vec();
    if !bytes.starts_with(b"/") {
        return Err(NON_LOCAL_ERROR.into());
    }
    while bytes.len() > 1 && bytes.ends_with(b"/") {
        bytes.pop();
    }
    if bytes.split(|&byte| byte == b'/').any(|part| part == b"..") {
        return Err(NON_LOCAL_ERROR.into());
    }
    Ok(PathBuf::from(OsString::from_vec(bytes)))
}

fn raw_url_has_parent_traversal(raw: &str) -> bool {
    let Some((_, rest)) = raw.split_once("://") else {
        return false;
    };
    let Some(path_start) = rest.find('/') else {
        return false;
    };
    rest[path_start..].split('/').any(is_dot_dot_segment)
}

fn is_dot_dot_segment(segment: &str) -> bool {
    // Match literal `..` as well as percent-encoded `.` (`%2e` / `%2E`).
    matches!(
        segment,
        ".." | ".%2e" | ".%2E" | "%2e." | "%2E." | "%2e%2e" | "%2e%2E" | "%2E%2e" | "%2E%2E"
    )
}
