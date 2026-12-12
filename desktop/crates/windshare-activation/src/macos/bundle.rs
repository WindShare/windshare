use std::{
    ffi::{OsStr, OsString},
    path::{Path, PathBuf},
};

#[cfg(test)]
#[path = "bundle_tests.rs"]
mod tests;

/// Environment flag set by the installed macOS CLI wrapper to mark an explicit
/// command-line entry point that should hand off to a Launch Services `.app` owner.
pub const CLI_LAUNCH_ENV: &str = "WINDSHARE_MACOS_CLI_LAUNCH";

pub(crate) const CONFIG_FILE_ENV: &str = "WINDSHARE_CONFIG_FILE";

/// Environment passed explicitly to a new Launch Services instance.
pub const FORWARDED_ENV_VARS: &[&str] = &[
    CONFIG_FILE_ENV,
    "WINDSHARE_TRACE",
    "WINDSHARE_MOTION_PROFILE",
    "RUST_LOG",
];

const PATH_ENV_VARS: &[&str] = &[CONFIG_FILE_ENV, "WINDSHARE_MOTION_PROFILE"];

/// Why a macOS launch resolved to a Launch Services `.app` handoff instead of
/// claiming single-instance ownership in-place.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum BundleHandoffReason {
    CliWrapper,
    UnbundledSymlink,
}

impl BundleHandoffReason {
    pub const fn as_str(self) -> &'static str {
        match self {
            Self::CliWrapper => "cli_wrapper",
            Self::UnbundledSymlink => "unbundled_symlink",
        }
    }
}

/// Startup ownership decision for macOS desktop launches.
#[derive(Clone, Debug, PartialEq, Eq)]
pub enum BundleHandoffPlan {
    /// Claim single-instance ownership in-place when uncontested.
    ElectInPlace,
    /// Deliver through single-instance IPC so an installed `.app` owner is always
    /// started and tracked by macOS Launch Services.
    DeliverToBundle {
        bundle: PathBuf,
        reason: BundleHandoffReason,
    },
}

/// Concrete owner spawn plan for macOS cold starts and closing-owner handoffs.
#[derive(Clone, Debug, PartialEq, Eq)]
pub enum OwnerLaunchSpec {
    /// Launch Services owns the GUI session so Dock drops and Finder Services
    /// keep working after the terminal closes.
    LaunchServices {
        bundle: PathBuf,
        compact: bool,
        environment: Vec<(&'static str, OsString)>,
    },
    /// Directly spawn an unbundled executable (for example `cargo run` or test harnesses).
    DirectExecutable { executable: PathBuf, compact: bool },
}

/// Returns `<Bundle>.app` when `executable` resides at `<Bundle>.app/Contents/MacOS/<exe>`.
pub fn app_bundle_root(executable: &Path) -> Option<PathBuf> {
    let macos_dir = executable.parent()?;
    if macos_dir.file_name() != Some(OsStr::new("MacOS")) {
        return None;
    }
    let contents_dir = macos_dir.parent()?;
    if contents_dir.file_name() != Some(OsStr::new("Contents")) {
        return None;
    }
    let bundle_dir = contents_dir.parent()?;
    let extension = bundle_dir.extension().and_then(OsStr::to_str)?;
    let has_stem = bundle_dir.file_stem().is_some_and(|stem| !stem.is_empty());
    if has_stem && extension.eq_ignore_ascii_case("app") {
        Some(bundle_dir.to_path_buf())
    } else {
        None
    }
}

/// Plans whether a macOS application invocation should hand off to a Launch Services
/// `.app` owner or claim single-instance ownership in-place.
///
/// Checking `app_bundle_root(raw_executable).is_none()` rather than comparing
/// `raw_executable != canonical_executable` avoids false positives when a `.app`
/// bundle lives under a symlinked parent directory (such as `/tmp` -> `/private/tmp`).
pub fn plan_bundle_handoff(
    raw_executable: &Path,
    canonical_executable: &Path,
    cli_wrapper_launch: bool,
) -> BundleHandoffPlan {
    let Some(bundle) = app_bundle_root(canonical_executable) else {
        return BundleHandoffPlan::ElectInPlace;
    };
    if cli_wrapper_launch {
        return BundleHandoffPlan::DeliverToBundle {
            bundle,
            reason: BundleHandoffReason::CliWrapper,
        };
    }
    if app_bundle_root(raw_executable).is_none() {
        return BundleHandoffPlan::DeliverToBundle {
            bundle,
            reason: BundleHandoffReason::UnbundledSymlink,
        };
    }
    BundleHandoffPlan::ElectInPlace
}

/// Builds the owner spawn specification for a macOS canonical executable path.
pub fn build_owner_launch_spec(
    executable: &Path,
    compact: bool,
    cwd: Option<&Path>,
    env_lookup: impl Fn(&'static str) -> Option<OsString>,
) -> OwnerLaunchSpec {
    let Some(bundle) = app_bundle_root(executable) else {
        return OwnerLaunchSpec::DirectExecutable {
            executable: executable.to_path_buf(),
            compact,
        };
    };

    let environment = FORWARDED_ENV_VARS
        .iter()
        .filter_map(|&name| {
            let value = env_lookup(name)?;
            Some((name, resolve_forwarded_env_value(name, value, cwd)))
        })
        .collect();
    OwnerLaunchSpec::LaunchServices {
        bundle,
        compact,
        environment,
    }
}

pub(super) fn resolve_forwarded_env_value(
    name: &str,
    value: OsString,
    cwd: Option<&Path>,
) -> OsString {
    if !PATH_ENV_VARS.contains(&name) || value.is_empty() {
        return value;
    }
    // Go treats every non-empty config value as a filename, including whitespace.
    if is_posix_absolute(&value)
        || (name != CONFIG_FILE_ENV && value.to_str().is_some_and(|text| text.trim().is_empty()))
    {
        return value;
    }
    let Some(cwd) = cwd else {
        return value;
    };
    join_posix_path(cwd, &value)
}

fn is_posix_absolute(value: &OsStr) -> bool {
    #[cfg(unix)]
    {
        use std::os::unix::ffi::OsStrExt;
        value.as_bytes().starts_with(b"/")
    }
    #[cfg(not(unix))]
    {
        value.to_str().is_some_and(|text| text.starts_with('/'))
    }
}

fn join_posix_path(cwd: &Path, relative: &OsStr) -> OsString {
    #[cfg(unix)]
    {
        cwd.join(relative).into_os_string()
    }
    #[cfg(not(unix))]
    {
        let mut joined = cwd.as_os_str().to_owned();
        if !cwd.to_str().is_some_and(|text| text.ends_with('/')) {
            joined.push("/");
        }
        joined.push(relative);
        joined
    }
}
