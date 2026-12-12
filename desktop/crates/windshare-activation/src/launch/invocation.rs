use crate::macos::bundle::CliLauncher;
use std::{io, path::PathBuf};

/// Identifies the caller independently of the requested mode. An installed
/// command can also run a preview or a diagnostic in the invoking process.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum LaunchOrigin {
    Desktop,
    InstalledCli(CliLauncher),
}

pub struct Invocation {
    origin: LaunchOrigin,
    #[cfg(target_os = "macos")]
    executable: io::Result<PathBuf>,
}

impl Invocation {
    #[cfg(target_os = "macos")]
    pub fn current() -> Self {
        let wrapper = std::env::var_os(crate::macos::bundle::CLI_LAUNCH_ENV)
            .is_some_and(|value| !value.is_empty());
        let (origin, executable) = resolve_macos(wrapper, std::env::current_exe(), |path| {
            std::fs::canonicalize(path)
        });
        Self { origin, executable }
    }

    #[cfg(not(target_os = "macos"))]
    pub const fn current() -> Self {
        Self {
            origin: LaunchOrigin::Desktop,
        }
    }

    pub const fn origin(&self) -> LaunchOrigin {
        self.origin
    }

    /// # Errors
    /// Returns executable discovery failures only when delivery requires a
    /// launch target. Independent previews and diagnostics need no target.
    pub fn into_executable(self) -> io::Result<PathBuf> {
        #[cfg(target_os = "macos")]
        {
            self.executable
        }
        #[cfg(not(target_os = "macos"))]
        {
            std::env::current_exe()
        }
    }
}

#[cfg(any(target_os = "macos", test))]
fn resolve_macos(
    wrapper: bool,
    raw: io::Result<PathBuf>,
    canonicalize: impl FnOnce(&std::path::Path) -> io::Result<PathBuf>,
) -> (LaunchOrigin, io::Result<PathBuf>) {
    // A wrapper remains responsible for errors even if discovery itself fails.
    let Ok(raw) = raw else {
        let origin = if wrapper {
            LaunchOrigin::InstalledCli(CliLauncher::Wrapper)
        } else {
            LaunchOrigin::Desktop
        };
        return (origin, raw);
    };
    let executable = canonicalize(&raw).unwrap_or_else(|_| raw.clone());
    let origin = crate::macos::bundle::cli_entry(&raw, &executable, wrapper)
        .map_or(LaunchOrigin::Desktop, LaunchOrigin::InstalledCli);
    (origin, Ok(executable))
}

#[cfg(test)]
#[path = "invocation_tests.rs"]
mod tests;
