//! `AppKit` asks its delegate before GPUI's non-cancellable `on_app_quit` notification.
use anyhow::{Context, Result, ensure};
use objc2::{
    Encode, RefEncode,
    encode::{EncodeArguments, EncodeReturn},
    ffi,
    runtime::{AnyClass, AnyObject, Imp, MethodImplementation, Sel},
    sel,
};
use objc2_app_kit::{NSApplication, NSApplicationTerminateReply};
use objc2_foundation::MainThreadMarker;
use std::{cell::OnceCell, ffi::CString, fmt::Write as _, ptr};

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
    register_callback(delegate)?;
    REQUEST.with(|slot| {
        ensure!(
            slot.set(Box::new(request)).is_ok(),
            "termination already registered"
        );
        Ok(())
    })
}

// AppKit can dispatch optional selectors even when the runtime has no
// NSApplicationDelegate protocol metadata. Derive the ABI from the same
// function pointer type we pass to class_addMethod, as objc2's ClassBuilder does.
fn method_encoding<M: MethodImplementation>() -> Result<CString> {
    let mut types = format!(
        "{}{}{}",
        M::Return::ENCODING_RETURN,
        M::Callee::ENCODING_REF,
        Sel::ENCODING
    );
    for argument in M::Arguments::ENCODINGS {
        write!(types, "{argument}")?;
    }
    Ok(CString::new(types)?)
}

fn register_callback(delegate: &AnyClass) -> Result<()> {
    let selector = sel!(applicationShouldTerminate:);
    ensure!(
        delegate.instance_method(selector).is_none(),
        "GPUI already handles application termination"
    );
    let types = method_encoding::<ShouldTerminate>()?;
    // SAFETY: ShouldTerminate matches the selector's receiver, arguments and
    // NSUInteger return type. class_addMethod only fills the missing selector,
    // preserving GPUI's delegate identity, launch, services and URL callbacks.
    let installed = unsafe {
        ffi::class_addMethod(
            ptr::from_ref(delegate).cast_mut(),
            selector,
            std::mem::transmute::<ShouldTerminate, Imp>(should_terminate),
            types.as_ptr(),
        )
    };
    ensure!(
        installed.as_bool(),
        "cannot register AppKit termination callback"
    );
    Ok(())
}

/// Resolve an outstanding `TerminateLater` outside GPUI's mutable app borrow.
///
/// # Panics
/// Panics outside the main thread.
pub fn reply(allow: bool) {
    let main = MainThreadMarker::new().expect("AppKit reply on main thread");
    NSApplication::sharedApplication(main).replyToApplicationShouldTerminate(allow);
}

#[cfg(test)]
#[path = "termination_tests.rs"]
mod tests;
