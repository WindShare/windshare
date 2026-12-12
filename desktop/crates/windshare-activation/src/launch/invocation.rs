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
        // argv[0] identifies the CLI after exec without leaving a marker in
        // the environment that Launch Services passes to the GUI process.
        let origin = match (origin, executable.as_deref()) {
            (LaunchOrigin::Desktop, Ok(path))
                if crate::macos::bundle::app_bundle_root(path).is_some() =>
            {
                isolated_launcher().map_or(origin, LaunchOrigin::InstalledCli)
            }
            _ => origin,
        };
        Self { origin, executable }
    }

    /// Run installed commands with a bounded environment before logging starts.
    ///
    /// # Errors
    /// Returns the OS error if the CLI cannot replace its process image.
    #[cfg(target_os = "macos")]
    pub fn prepare_cli(&self, arguments: &super::StandardArgs) -> io::Result<()> {
        use std::{env, os::unix::process::CommandExt, process::Command};

        let (LaunchOrigin::InstalledCli(launcher), Ok(path)) = (self.origin, &self.executable)
        else {
            return Ok(());
        };
        if isolated_launcher().is_some()
            || !matches!(
                arguments.clone().parse(&env::current_dir()?),
                Ok(super::Launch::Application { .. })
            )
        {
            return Ok(());
        }
        // NSWorkspace overlays its configuration on the caller's environment.
        // Replace the CLI in place so AppKit cannot inherit shell secrets or
        // the wrapper marker. Mutating the live environment is unsafe on Unix.
        let mut command = Command::new(path);
        command
            .arg0(launcher_argv0(launcher))
            .args(env::args_os().skip(1))
            .env_clear();
        for key in SESSION_ENV
            .iter()
            .chain(crate::macos::bundle::FORWARDED_ENV_VARS)
        {
            if let Some(value) = env::var_os(key) {
                command.env(key, value);
            }
        }
        Err(command.exec())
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

#[cfg(target_os = "macos")]
const SESSION_ENV: &[&str] = &[
    "HOME", "USER", "LOGNAME", "TMPDIR", "LANG", "LC_ALL", "LC_CTYPE",
];

#[cfg(target_os = "macos")]
const fn launcher_argv0(launcher: CliLauncher) -> &'static str {
    match launcher {
        CliLauncher::Wrapper => "windshare:cli-wrapper",
        CliLauncher::ExternalSymlink => "windshare:cli-symlink",
    }
}

#[cfg(target_os = "macos")]
fn isolated_launcher() -> Option<CliLauncher> {
    let program = std::env::args_os().next()?;
    [CliLauncher::Wrapper, CliLauncher::ExternalSymlink]
        .into_iter()
        .find(|&launcher| program == launcher_argv0(launcher))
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
