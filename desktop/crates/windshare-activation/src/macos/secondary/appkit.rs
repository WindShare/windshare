use super::Selection;
use crate::{EntrySource, ShareIntent, macos::open_urls::parse_native_urls};
use anyhow::Context as _;
use objc2::{
    DefinedClass, MainThreadOnly, define_class, msg_send,
    rc::{Retained, autoreleasepool},
    runtime::ProtocolObject,
};
use objc2_app_kit::{
    NSApplication, NSApplicationActivationPolicy, NSApplicationDelegate, NSEvent,
    NSEventModifierFlags, NSEventType,
};
use objc2_foundation::{
    MainThreadMarker, NSArray, NSNotification, NSObject, NSObjectProtocol, NSPoint, NSURL,
};
use std::cell::RefCell;

struct LaunchEvents {
    selections: RefCell<Vec<Selection>>,
    wake: Retained<NSEvent>,
}

define_class!(
    // SAFETY: NSObject has no subclassing requirements and the delegate is main-thread only.
    #[unsafe(super = NSObject)]
    #[thread_kind = MainThreadOnly]
    #[ivars = LaunchEvents]
    struct WindShareLaunchDelegate;

    // SAFETY: NSObject supplies the NSObjectProtocol implementation.
    unsafe impl NSObjectProtocol for WindShareLaunchDelegate {}

    // SAFETY: Both callbacks use the main-thread NSApplicationDelegate signatures.
    unsafe impl NSApplicationDelegate for WindShareLaunchDelegate {
        #[unsafe(method(application:openURLs:))]
        fn open_urls(&self, _app: &NSApplication, urls: &NSArray<NSURL>) {
            // Keep each user selection atomic. IPC can block while the owner is starting,
            // so finish the Launch Services handshake before attempting delivery.
            let selection = parse_native_urls(urls)
                .map(|roots| ShareIntent::new(EntrySource::FileManager, roots));
            self.ivars().selections.borrow_mut().push(selection);
        }

        #[unsafe(method(applicationDidFinishLaunching:))]
        fn did_finish_launching(&self, _notification: &NSNotification) {
            // AppKit dispatches launch documents before didFinishLaunching. stop: alone
            // can leave run blocked waiting for another event in a windowless process.
            let app = NSApplication::sharedApplication(self.mtm());
            app.postEvent_atStart(&self.ivars().wake, true);
            app.stop(None);
        }
    }
);

pub(super) fn launch_selections() -> anyhow::Result<Vec<Selection>> {
    autoreleasepool(|_| run_until_launched())
}

fn run_until_launched() -> anyhow::Result<Vec<Selection>> {
    let mtm = MainThreadMarker::new().context("WindShare must launch on the main thread")?;
    let app = NSApplication::sharedApplication(mtm);
    let _ = app.setActivationPolicy(NSApplicationActivationPolicy::Accessory);
    let wake = NSEvent::otherEventWithType_location_modifierFlags_timestamp_windowNumber_context_subtype_data1_data2(
        NSEventType::ApplicationDefined, NSPoint::default(), NSEventModifierFlags::empty(),
        0.0, 0, None, 0, 0, 0,
    ).context("Could not create a WindShare launch event")?;
    let this = WindShareLaunchDelegate::alloc(mtm).set_ivars(LaunchEvents {
        selections: RefCell::default(),
        wake,
    });
    // SAFETY: NSObject's designated initializer takes no arguments.
    let delegate: Retained<WindShareLaunchDelegate> = unsafe { msg_send![super(this), init] };
    app.setDelegate(Some(ProtocolObject::from_ref(&*delegate)));
    app.run();
    app.setDelegate(None);
    Ok(delegate.ivars().selections.take())
}
