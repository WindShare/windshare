//! `AppKit` asks its delegate before GPUI's non-cancellable `on_app_quit` notification.
use anyhow::{Context, Result, ensure};
use objc2::{
    ffi,
    runtime::{AnyClass, AnyObject, AnyProtocol, Bool, Imp, Sel},
    sel,
};
use objc2_app_kit::{NSApplication, NSApplicationTerminateReply};
use objc2_foundation::MainThreadMarker;
use std::{cell::OnceCell, ptr};

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Decision {
    Allow,
    Defer,
    Cancel,
}

thread_local! {
    // AppKit owns one delegate for the process and invokes it on the main thread.
    static REQUEST: OnceCell<Box<dyn Fn() -> Decision>> = const { OnceCell::new() };
}

type ShouldTerminate = extern "C-unwind" fn(
    *const AnyObject,
    Sel,
    *const NSApplication,
) -> NSApplicationTerminateReply;

extern "C-unwind" fn should_terminate(
    _: *const AnyObject,
    _: Sel,
    _: *const NSApplication,
) -> NSApplicationTerminateReply {
    let decision = REQUEST.with(|slot| slot.get().map_or(Decision::Cancel, |request| request()));
    match decision {
        Decision::Allow => NSApplicationTerminateReply::TerminateNow,
        Decision::Defer => NSApplicationTerminateReply::TerminateLater,
        Decision::Cancel => NSApplicationTerminateReply::TerminateCancel,
    }
}

/// Install once before GPUI assigns the delegate, so `AppKit` sees the optional selector
/// even if it caches the delegate's capabilities at assignment time.
///
/// # Errors
/// Fails at launch if the pinned GPUI backend changes its delegate contract.
pub fn install(request: impl Fn() -> Decision + 'static) -> Result<()> {
    ensure!(
        MainThreadMarker::new().is_some(),
        "AppKit requires the main thread"
    );
    let delegate =
        AnyClass::get(c"GPUIApplicationDelegate").context("missing GPUI application delegate")?;
    let protocol = AnyProtocol::get(c"NSApplicationDelegate")
        .context("missing AppKit application delegate protocol")?;
    let selector = sel!(applicationShouldTerminate:);
    ensure!(
        delegate.instance_method(selector).is_none(),
        "GPUI already handles application termination"
    );
    // SAFETY: Both runtime objects are permanent. Ask AppKit for its optional
    // instance method encoding instead of hardcoding a platform ABI.
    let description =
        unsafe { ffi::protocol_getMethodDescription(protocol, selector, Bool::NO, Bool::YES) };
    ensure!(
        !description.types.is_null(),
        "missing AppKit termination signature"
    );
    // SAFETY: ShouldTerminate matches the selector's receiver, arguments and
    // NSUInteger return type. class_addMethod only fills the missing selector,
    // preserving GPUI's delegate identity, launch, services and URL callbacks.
    let installed = unsafe {
        ffi::class_addMethod(
            ptr::from_ref(delegate).cast_mut(),
            selector,
            std::mem::transmute::<ShouldTerminate, Imp>(should_terminate),
            description.types,
        )
    };
    ensure!(
        installed.as_bool(),
        "cannot register AppKit termination callback"
    );
    REQUEST.with(|slot| {
        ensure!(
            slot.set(Box::new(request)).is_ok(),
            "termination already registered"
        );
        Ok(())
    })
}

/// Resolve an outstanding `TerminateLater` outside GPUI's mutable app borrow.
///
/// # Panics
/// Panics outside the main thread.
pub fn reply(allow: bool) {
    let main = MainThreadMarker::new().expect("AppKit reply on main thread");
    NSApplication::sharedApplication(main).replyToApplicationShouldTerminate(allow);
}
