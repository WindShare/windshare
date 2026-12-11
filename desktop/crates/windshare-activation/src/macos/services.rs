use super::provenance::validate_selection;
use crate::macos_urls::{EMPTY_SELECTION_ERROR, NON_LOCAL_ERROR};
use objc2::{ClassType, DefinedClass, MainThreadOnly, define_class, msg_send, rc::Retained};
use objc2_app_kit::{NSApplication, NSPasteboard, NSPasteboardTypeFileURL};
use objc2_foundation::{MainThreadMarker, NSObject, NSObjectProtocol, NSString, NSURL};
use std::{
    ffi::{CStr, OsString},
    os::unix::ffi::OsStringExt,
    path::PathBuf,
};

type ServiceHandler = Box<dyn Fn(Vec<PathBuf>) -> Result<(), String>>;

struct ServicesIvars {
    handler: ServiceHandler,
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
    fn new(handler: ServiceHandler, mtm: MainThreadMarker) -> Retained<Self> {
        let this = Self::alloc(mtm).set_ivars(ServicesIvars { handler });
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
    let provider = ServicesProvider::new(Box::new(handler), mtm);
    let app = NSApplication::sharedApplication(mtm);
    // SAFETY: `ServicesRegistration` retains `provider` for as long as it remains installed
    // on `NSApplication`, and clears `servicesProvider` in `Drop`.
    unsafe {
        app.setServicesProvider(Some(provider.as_super().as_super()));
    }
    tracing::info!(event = "activation.macos_services_installed");
    Some(ServicesRegistration {
        _provider: provider,
        mtm,
    })
}

/// Extracts and validates local filesystem paths from an `AppKit` Services `NSPasteboard`.
///
/// Resolves `file:///.file/id=...` file-reference URLs via `NSURL::filePathURL` before
/// reading raw POSIX path bytes via `fileSystemRepresentation`.
///
/// # Errors
/// Returns a user-facing error when no local file URLs are present, any selected item is
/// non-local, or provenance checks reject a cloud placeholder.
pub(crate) fn extract_pasteboard_file_paths(
    pasteboard: &NSPasteboard,
) -> Result<Vec<PathBuf>, String> {
    let Some(items) = pasteboard.pasteboardItems() else {
        return Err(EMPTY_SELECTION_ERROR.into());
    };
    if items.count() == 0 {
        return Err(EMPTY_SELECTION_ERROR.into());
    }
    // SAFETY: `NSPasteboardTypeFileURL` is an immutable AppKit static constant.
    let file_url_type = unsafe { NSPasteboardTypeFileURL };
    let mut roots = Vec::with_capacity(items.count());
    for item in &items {
        let Some(raw_url) = item.stringForType(file_url_type) else {
            return Err(NON_LOCAL_ERROR.into());
        };
        roots.push(resolve_nsurl_path(&raw_url)?);
    }
    validate_selection(roots)
}

fn resolve_nsurl_path(raw_url: &NSString) -> Result<PathBuf, String> {
    let url = NSURL::URLWithString(raw_url).ok_or_else(|| NON_LOCAL_ERROR.to_owned())?;
    if !url.isFileURL() {
        return Err(NON_LOCAL_ERROR.into());
    }
    // Resolve Finder `file:///.file/id=...` file-reference URLs to canonical path URLs.
    let path_url = url.filePathURL().unwrap_or(url);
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
    Ok(PathBuf::from(OsString::from_vec(bytes)))
}
