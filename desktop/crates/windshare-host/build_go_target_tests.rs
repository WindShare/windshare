use crate::build_go_target::{HostGoTarget, NO_GO_FLAGS};
use std::{ffi::OsStr, process::Command};

#[test]
fn maps_supported_desktop_targets_to_go_os_and_arch() {
    assert_eq!(
        HostGoTarget::from_cargo("windows", "x86_64", Some("little")),
        Some(HostGoTarget {
            library_name: "windshare_host.dll",
            goos: "windows",
            goarch: Some("amd64"),
        }),
    );
    assert_eq!(
        HostGoTarget::from_cargo("macos", "aarch64", Some("little")),
        Some(HostGoTarget {
            library_name: "libwindshare_host.dylib",
            goos: "darwin",
            goarch: Some("arm64"),
        }),
    );
    assert_eq!(
        HostGoTarget::from_cargo("linux", "x86_64", Some("little")),
        Some(HostGoTarget {
            library_name: "libwindshare_host.so",
            goos: "linux",
            goarch: Some("amd64"),
        }),
    );
    assert_eq!(
        HostGoTarget::from_cargo("linux", "powerpc64", Some("little")),
        Some(HostGoTarget {
            library_name: "libwindshare_host.so",
            goos: "linux",
            goarch: Some("ppc64le"),
        }),
    );
    assert_eq!(
        HostGoTarget::from_cargo("linux", "powerpc64", Some("big")),
        Some(HostGoTarget {
            library_name: "libwindshare_host.so",
            goos: "linux",
            goarch: Some("ppc64"),
        }),
    );
    assert_eq!(
        HostGoTarget::from_cargo("linux", "unknown-arch", None),
        Some(HostGoTarget {
            library_name: "libwindshare_host.so",
            goos: "linux",
            goarch: None,
        }),
    );
    assert_eq!(
        HostGoTarget::from_cargo("freebsd", "x86_64", Some("little")),
        None,
    );
}

#[test]
fn apply_pins_target_without_disabling_goenv() {
    let target = HostGoTarget::from_cargo("macos", "aarch64", Some("little"))
        .expect("supported desktop target");
    let mut command = Command::new("go");
    target.apply(&mut command);

    let envs: Vec<_> = command.get_envs().collect();
    assert!(envs.contains(&(OsStr::new("GOOS"), Some(OsStr::new("darwin")))));
    assert!(envs.contains(&(OsStr::new("GOARCH"), Some(OsStr::new("arm64")))));
    assert!(
        !envs.iter().any(|(key, _)| *key == OsStr::new("GOENV")),
        "build.rs must preserve caller GOENV settings (GOPROXY, caches, CC)",
    );
}

#[test]
fn no_go_flags_is_non_empty_whitespace() {
    assert_ne!(NO_GO_FLAGS, "");
    assert_eq!(NO_GO_FLAGS.trim(), "");
}
