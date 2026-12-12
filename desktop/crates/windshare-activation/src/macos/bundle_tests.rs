use super::{
    BundleHandoffPlan, BundleHandoffReason, CLI_LAUNCH_ENV, OwnerLaunchSpec, app_bundle_root,
    build_owner_launch_spec, plan_bundle_handoff,
};
use std::{
    collections::HashMap,
    ffi::OsString,
    path::{Path, PathBuf},
};

#[test]
fn app_bundle_root_recognizes_bundle_executables_and_rejects_non_bundles() {
    assert_eq!(
        app_bundle_root(Path::new(
            "/Applications/WindShare.app/Contents/MacOS/windshare"
        )),
        Some(PathBuf::from("/Applications/WindShare.app"))
    );
    assert_eq!(
        app_bundle_root(Path::new(
            "/Users/alice/Applications/WindShare Dev.APP/Contents/MacOS/windshare"
        )),
        Some(PathBuf::from("/Users/alice/Applications/WindShare Dev.APP"))
    );
    for non_bundle in [
        "/usr/local/bin/windshare",
        "/Users/alice/repo/desktop/.target/debug/windshare",
        "/Applications/WindShare.app/Contents/Frameworks/libwindshare_host.dylib",
        "/Applications/WindShare.app/MacOS/windshare",
        "/.app/Contents/MacOS/windshare",
    ] {
        assert_eq!(
            app_bundle_root(Path::new(non_bundle)),
            None,
            "unexpected bundle root for {non_bundle}"
        );
    }
}

#[test]
fn plan_bundle_handoff_separates_cli_launches_from_bundle_and_dev_launches() {
    let bundle_exe = Path::new("/Applications/WindShare.app/Contents/MacOS/windshare");
    let expected_bundle = PathBuf::from("/Applications/WindShare.app");

    // Installed CLI wrapper invokes the canonical executable with CLI_LAUNCH_ENV set.
    assert_eq!(
        plan_bundle_handoff(bundle_exe, bundle_exe, true),
        BundleHandoffPlan::DeliverToBundle {
            bundle: expected_bundle.clone(),
            reason: BundleHandoffReason::CliWrapper,
        }
    );

    // Manual or Homebrew symlink outside the bundle still hands off automatically.
    assert_eq!(
        plan_bundle_handoff(Path::new("/opt/homebrew/bin/windshare"), bundle_exe, false),
        BundleHandoffPlan::DeliverToBundle {
            bundle: expected_bundle,
            reason: BundleHandoffReason::UnbundledSymlink,
        }
    );

    // Direct Launch Services launch (including under symlinked parents like /tmp -> /private/tmp)
    // must claim ownership in-place without looping.
    assert_eq!(
        plan_bundle_handoff(bundle_exe, bundle_exe, false),
        BundleHandoffPlan::ElectInPlace
    );
    assert_eq!(
        plan_bundle_handoff(
            Path::new("/tmp/WindShare.app/Contents/MacOS/windshare"),
            Path::new("/private/tmp/WindShare.app/Contents/MacOS/windshare"),
            false,
        ),
        BundleHandoffPlan::ElectInPlace
    );

    // Unbundled `cargo run` binaries stay in-place even if CLI_LAUNCH_ENV is set in the shell.
    let cargo_exe = Path::new("/Users/alice/repo/desktop/.target/debug/windshare");
    assert_eq!(
        plan_bundle_handoff(cargo_exe, cargo_exe, true),
        BundleHandoffPlan::ElectInPlace
    );
}

#[test]
fn bundle_launch_preserves_compact_mode_and_forwards_only_runtime_env() {
    let bundle_exe = Path::new("/Applications/WindShare Dev.app/Contents/MacOS/windshare");
    let env = HashMap::from([
        ("WINDSHARE_CONFIG_FILE", "./dev/config.json"),
        ("WINDSHARE_TRACE", "1"),
        ("WINDSHARE_MOTION_PROFILE", "/tmp/motion.csv"),
        ("RUST_LOG", "windshare_desktop=debug"),
        (CLI_LAUNCH_ENV, "1"),
        ("UNRELATED_SECRET", "ignore-me"),
    ]);

    let spec = build_owner_launch_spec(
        bundle_exe,
        true,
        Some(Path::new("/Users/alice/project")),
        |name| env.get(name).map(OsString::from),
    );
    assert_eq!(
        spec,
        OwnerLaunchSpec::LaunchServices {
            bundle: PathBuf::from("/Applications/WindShare Dev.app"),
            compact: true,
            environment: vec![
                (
                    "WINDSHARE_CONFIG_FILE",
                    OsString::from("/Users/alice/project/./dev/config.json")
                ),
                ("WINDSHARE_TRACE", OsString::from("1")),
                (
                    "WINDSHARE_MOTION_PROFILE",
                    OsString::from("/tmp/motion.csv")
                ),
                ("RUST_LOG", OsString::from("windshare_desktop=debug")),
            ],
        }
    );
}

#[test]
fn build_owner_launch_spec_resolves_whitespace_filenames_and_preserves_direct_launch() {
    let bundle_exe = Path::new("/Applications/WindShare.app/Contents/MacOS/windshare");
    let empty_spec =
        build_owner_launch_spec(bundle_exe, false, Some(Path::new("/Users/alice")), |name| {
            (name == "WINDSHARE_CONFIG_FILE").then(OsString::new)
        });
    assert!(
        matches!(empty_spec, OwnerLaunchSpec::LaunchServices { environment, .. }
        if environment == [("WINDSHARE_CONFIG_FILE", OsString::new())])
    );
    let blank_spec =
        build_owner_launch_spec(bundle_exe, false, Some(Path::new("/Users/alice")), |name| {
            (name == "WINDSHARE_CONFIG_FILE").then(|| OsString::from("   "))
        });
    assert_eq!(
        blank_spec,
        OwnerLaunchSpec::LaunchServices {
            bundle: PathBuf::from("/Applications/WindShare.app"),
            compact: false,
            environment: vec![("WINDSHARE_CONFIG_FILE", OsString::from("/Users/alice/   "))],
        }
    );

    let cargo_exe = Path::new("/Users/alice/repo/desktop/.target/debug/windshare");
    let direct_spec = build_owner_launch_spec(cargo_exe, true, None, |_| None);
    assert_eq!(
        direct_spec,
        OwnerLaunchSpec::DirectExecutable {
            executable: cargo_exe.to_path_buf(),
            compact: true,
        }
    );

    // Ensure `std::env::var_os` satisfies `env_lookup` directly without HRTB errors.
    let live_env_spec = build_owner_launch_spec(bundle_exe, false, None, std::env::var_os);
    assert!(matches!(
        live_env_spec,
        OwnerLaunchSpec::LaunchServices { .. }
    ));
}
