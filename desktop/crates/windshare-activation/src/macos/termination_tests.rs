use super::register_callback;
use objc2::{class, runtime::ClassBuilder, sel};
use objc2_app_kit::{NSApplication, NSApplicationTerminateReply};

#[test]
fn registers_the_appkit_termination_signature_once() {
    // Class mutations last for the whole process, so keep GPUI's delegate untouched.
    let delegate = ClassBuilder::new(c"WindShareTestTerminationDelegate", class!(NSObject))
        .unwrap()
        .register();
    register_callback(delegate).unwrap();
    delegate
        .verify_sel::<(&NSApplication,), NSApplicationTerminateReply>(
            sel!(applicationShouldTerminate:),
        )
        .unwrap();
    assert!(register_callback(delegate).is_err());
}
