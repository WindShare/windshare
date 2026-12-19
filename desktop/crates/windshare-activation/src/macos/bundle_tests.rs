use super::{
    CLI_LAUNCH_ENV, CliLauncher, LaunchServicesRequest, OwnerLaunchSpec, StartupFeedback,
    app_bundle_root, build_owner_launch_spec, cli_entry,
};
use crate::{OwnerLaunch, launch::LaunchOrigin};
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
fn cli_entry_separates_cli_launches_from_bundle_and_dev_launches() {
    let bundle_exe = Path::new("/Applications/WindShare.app/Contents/MacOS/windshare");

    // Installed CLI wrapper invokes the canonical executable with CLI_LAUNCH_ENV set.
    assert_eq!(
        cli_entry(bundle_exe, bundle_exe, true),
        Some(CliLauncher::Wrapper)
    );

    // Manual or Homebrew symlink outside the bundle still hands off automatically.
    assert_eq!(
        cli_entry(Path::new("/opt/homebrew/bin/windshare"), bundle_exe, false),
        Some(CliLauncher::ExternalSymlink)
    );

    // Direct Launch Services launch (including under symlinked parents like /tmp -> /private/tmp)
    // must claim ownership in-place without looping.
    assert_eq!(cli_entry(bundle_exe, bundle_exe, false), None);
    assert_eq!(
        cli_entry(
            Path::new("/tmp/WindShare.app/Contents/MacOS/windshare"),
            Path::new("/private/tmp/WindShare.app/Contents/MacOS/windshare"),
            false,
        ),
        None
    );

    // Unbundled `cargo run` binaries stay in-place even if CLI_LAUNCH_ENV is set in the shell.
    let cargo_exe = Path::new("/Users/alice/repo/desktop/.target/debug/windshare");
    assert_eq!(cli_entry(cargo_exe, cargo_exe, true), None);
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
        OwnerLaunch::from_invocation(
            bundle_exe,
            LaunchOrigin::InstalledCli(CliLauncher::ExternalSymlink),
        )
        .with_compact(true),
        Some(Path::new("/Users/alice/project")),
        |name| env.get(name).map(OsString::from),
    );
    assert_eq!(
        spec,
        OwnerLaunchSpec::LaunchServices(LaunchServicesRequest {
            bundle: PathBuf::from("/Applications/WindShare Dev.app"),
            origin: LaunchOrigin::InstalledCli(CliLauncher::ExternalSymlink),
            startup_feedback: StartupFeedback::Launcher,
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
        })
    );
}

#[test]
fn dock_successors_keep_desktop_launch_policy_and_delegate_startup_failures() {
    let plan = |path: &str| {
        build_owner_launch_spec(
            OwnerLaunch::dock_handoff(Path::new(path)).with_compact(true),
            None,
            |_| None,
        )
    };
    assert!(matches!(
        plan("/Applications/WindShare.app/Contents/MacOS/windshare"),
        OwnerLaunchSpec::LaunchServices(LaunchServicesRequest {
            origin: LaunchOrigin::Desktop,
            startup_feedback: StartupFeedback::Launcher,
            compact: true,
            ..
        })
    ));
    assert!(matches!(
        plan("/target/debug/windshare"),
        OwnerLaunchSpec::DirectExecutable {
            startup_feedback: StartupFeedback::Launcher,
            compact: true,
            ..
        }
    ));
}

#[test]
fn build_owner_launch_spec_resolves_whitespace_filenames_and_preserves_direct_launch() {
    let bundle_exe = Path::new("/Applications/WindShare.app/Contents/MacOS/windshare");
    let launch = OwnerLaunch::new(bundle_exe);
    let empty_spec = build_owner_launch_spec(launch, Some(Path::new("/Users/alice")), |name| {
        (name == "WINDSHARE_CONFIG_FILE").then(OsString::new)
    });
    assert!(
        matches!(empty_spec, OwnerLaunchSpec::LaunchServices(request)
        if request.environment == [("WINDSHARE_CONFIG_FILE", OsString::new())])
    );
    let blank_spec = build_owner_launch_spec(launch, Some(Path::new("/Users/alice")), |name| {
        (name == "WINDSHARE_CONFIG_FILE").then(|| OsString::from("   "))
    });
    assert_eq!(
        blank_spec,
        OwnerLaunchSpec::LaunchServices(LaunchServicesRequest {
            bundle: PathBuf::from("/Applications/WindShare.app"),
            origin: LaunchOrigin::Desktop,
            startup_feedback: StartupFeedback::Application,
            compact: false,
            environment: vec![("WINDSHARE_CONFIG_FILE", OsString::from("/Users/alice/   "))],
        })
    );

    let cargo_exe = Path::new("/Users/alice/repo/desktop/.target/debug/windshare");
    let direct = OwnerLaunch::new(cargo_exe).with_compact(true);
    let direct_spec = build_owner_launch_spec(direct, None, |_| None);
    assert_eq!(
        direct_spec,
        OwnerLaunchSpec::DirectExecutable {
            executable: cargo_exe.to_path_buf(),
            startup_feedback: StartupFeedback::Application,
            compact: true,
        }
    );

    // Ensure `std::env::var_os` satisfies `env_lookup` directly without HRTB errors.
    let live_env_spec = build_owner_launch_spec(launch, None, std::env::var_os);
    assert!(matches!(live_env_spec, OwnerLaunchSpec::LaunchServices(_)));
}
