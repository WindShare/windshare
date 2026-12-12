#![cfg(windows)]

use std::process::{Command, Stdio};
use windows::Win32::{
    System::Com::CoTaskMemFree, UI::Shell::GetCurrentProcessExplicitAppUserModelID,
};
use windshare_activation::windows::TaskbarIdentity;

// The Windows identity is process-wide, so keep the round trip in its own test binary.
#[test]
fn launcher_uses_its_channel_identity_for_an_unpackaged_child() {
    let identity = TaskbarIdentity {
        unpackaged_id: "WindShare.Tests.Unpackaged",
        display_name: "WindShare Test",
    };
    let mut child = Command::new(std::env::current_exe().unwrap())
        .arg("--list")
        .stdout(Stdio::null())
        .spawn()
        .unwrap();
    let result = identity.associate_launcher(&child);
    assert!(child.wait().unwrap().success());
    result.unwrap();

    // SAFETY: Shell returns a terminated COM allocation owned by the caller.
    let actual = unsafe {
        let id = GetCurrentProcessExplicitAppUserModelID().unwrap();
        let text = id.to_string();
        CoTaskMemFree(Some(id.0.cast()));
        text.unwrap()
    };
    assert_eq!(actual, identity.unpackaged_id);
}
