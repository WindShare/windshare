use super::{open_urls::resolve_file_url, urls::SelectionUrlError};
use crate::MAX_SELECTED_ROOTS;
use objc2::{ClassType, DefinedClass, MainThreadOnly, define_class, msg_send, rc::Retained};
use objc2_app_kit::{NSApplication, NSPasteboard, NSPasteboardTypeFileURL};
use objc2_foundation::{MainThreadMarker, NSObject, NSObjectProtocol, NSString};
use std::path::PathBuf;

type ServiceHandler = Box<dyn Fn(Vec<PathBuf>) -> Result<(), String>>;
type SelectionErrorFormatter = Box<dyn Fn(SelectionUrlError) -> String>;

struct ServicesIvars {
    handler: ServiceHandler,
    format_selection_error: SelectionErrorFormatter,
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
            match extract_pasteboard_file_paths(pasteboard) {
                Ok(roots) => match (self.ivars().handler)(roots) {
                    Ok(()) => {
                        tracing::info!(event = "activation.macos_service_accepted");
                    }
                    Err(message) => {
                        tracing::warn!(
                            event = "activation.macos_service_rejected",
                            reason = "application_rejected",
                            detail = %message
                        );
                        // SAFETY: `error_out` is the out-parameter passed by AppKit's Services dispatch.
                        unsafe { write_service_error(error_out, &message) };
                    }
                },
                Err(error) => {
                    tracing::warn!(
                        event = "activation.macos_service_rejected",
                        reason = error.reason()
                    );
                    let message = (self.ivars().format_selection_error)(error);
                    // SAFETY: `error_out` is the out-parameter passed by AppKit's Services dispatch.
                    unsafe { write_service_error(error_out, &message) };
                }
            }
        }
    }
);

unsafe fn write_service_error(error_out: *mut *mut NSString, message: &str) {
    if !error_out.is_null() {
        let ns_error = NSString::from_str(message);
        // SAFETY: `error_out` is a non-null `NSString **` provided by AppKit's
        // Services dispatch; returning an autoreleased pointer matches Cocoa's
        // Services error out-parameter contract.
        unsafe {
            *error_out = Retained::autorelease_ptr(ns_error);
        }
    }
}

impl ServicesProvider {
    fn new(
        handler: ServiceHandler,
        format_selection_error: SelectionErrorFormatter,
        mtm: MainThreadMarker,
    ) -> Retained<Self> {
        let this = Self::alloc(mtm).set_ivars(ServicesIvars {
            handler,
            format_selection_error,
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
/// `handler` admits validated local filesystem selections and returns any user-facing
/// rejection message; `format_selection_error` formats categorized pasteboard rejections
/// in the caller's active UI language.
///
/// Returns `None` if invoked off the `AppKit` main thread.
pub fn install<F, E>(handler: F, format_selection_error: E) -> Option<ServicesRegistration>
where
    F: Fn(Vec<PathBuf>) -> Result<(), String> + 'static,
    E: Fn(SelectionUrlError) -> String + 'static,
{
    let mtm = MainThreadMarker::new()?;
    let app = NSApplication::sharedApplication(mtm);
    let provider = ServicesProvider::new(Box::new(handler), Box::new(format_selection_error), mtm);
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
/// Delegates URL validation and Finder `file:///.file/id=...` resolution to the shared
/// macOS URL parser. Cloud placeholder detection remains the responsibility of Go `osfs`.
///
/// # Errors
/// Returns a categorized [`SelectionUrlError`] when the pasteboard is empty, exceeds
/// [`crate::MAX_SELECTED_ROOTS`], or contains any non-local, unresolvable, or malformed file URL.
pub(super) fn extract_pasteboard_file_paths(
    pasteboard: &NSPasteboard,
) -> Result<Vec<PathBuf>, SelectionUrlError> {
    let Some(items) = pasteboard.pasteboardItems() else {
        return Err(SelectionUrlError::Empty);
    };
    let count = items.count();
    if count == 0 {
        return Err(SelectionUrlError::Empty);
    }
    if count > MAX_SELECTED_ROOTS {
        return Err(SelectionUrlError::TooManyItems);
    }
    // SAFETY: `NSPasteboardTypeFileURL` is an immutable AppKit static constant.
    let file_url_type = unsafe { NSPasteboardTypeFileURL };
    let mut roots = Vec::with_capacity(count);
    for item in &items {
        let Some(raw_url) = item.stringForType(file_url_type) else {
            return Err(SelectionUrlError::NonLocal);
        };
        roots.push(resolve_file_url(&raw_url.to_string())?);
    }
    Ok(roots)
}
