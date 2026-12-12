use super::{CliLauncher, LaunchOrigin, resolve_macos};
use std::{io, path::PathBuf};

#[test]
fn installed_commands_reuse_the_resolved_bundle_for_delivery() {
    let bundle = PathBuf::from("/Applications/WindShare.app/Contents/MacOS/windshare");
    for (path, wrapper, expected) in [
        (bundle.clone(), true, CliLauncher::Wrapper),
        (
            PathBuf::from("/usr/local/bin/windshare"),
            false,
            CliLauncher::ExternalSymlink,
        ),
    ] {
        let (origin, target) = resolve_macos(wrapper, Ok(path), |_| Ok(bundle.clone()));
        assert_eq!(origin, LaunchOrigin::InstalledCli(expected));
        assert_eq!(target.unwrap(), bundle);
    }
}

#[test]
fn wrapper_owns_errors_even_if_executable_discovery_fails() {
    let (origin, target) = resolve_macos(true, Err(io::ErrorKind::NotFound.into()), |_| {
        panic!("there is no executable to resolve")
    });
    assert_eq!(origin, LaunchOrigin::InstalledCli(CliLauncher::Wrapper));
    assert_eq!(target.unwrap_err().kind(), io::ErrorKind::NotFound);
}
