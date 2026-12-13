#![cfg_attr(all(windows, not(test)), windows_subsystem = "windows")]

#[cfg(windows)]
#[path = "localization/locale.rs"]
mod locale;
#[cfg(windows)]
#[path = "localization/startup.rs"]
mod localization;
#[cfg(windows)]
mod logging;
#[cfg(windows)]
#[path = "preferences/reader.rs"]
mod preferences;
#[cfg(windows)]
mod private_fs;

#[cfg(windows)]
use gpui as _; // Retain GPUI's Windows manifest on the process image.
#[cfg(windows)]
use libloading::Library;
#[cfg(windows)]
use std::{
    env, io,
    mem::ManuallyDrop,
    path::Path,
    process::{Command, ExitCode},
};
#[cfg(windows)]
use windshare_activation::{
    launch::{self, LaunchKind, StartupMode},
    windows::{dispatch, installation, share_target, show_failure},
};

#[cfg(all(windows, test))]
#[path = "bootstrap_tests.rs"]
mod tests;

#[cfg(not(windows))]
fn main() -> std::process::ExitCode {
    eprintln!("windshare-bootstrap requires Windows");
    std::process::ExitCode::FAILURE
}

#[cfg(windows)]
#[derive(Debug)]
enum BootstrapError {
    Installation(io::Error),
    RuntimeLoad(libloading::Error),
    Activation(anyhow::Error),
    Launch(io::Error),
}

#[cfg(windows)]
impl BootstrapError {
    const fn stage(&self) -> &'static str {
        match self {
            Self::Installation(_) => "installation",
            Self::RuntimeLoad(_) => "runtime_load",
            Self::Activation(_) => "activation",
            Self::Launch(_) => "launch",
        }
    }

    fn message(&self) -> String {
        use std::error::Error as _;

        const LOAD_FAILED: &str = "Could not load the WindShare desktop runtime.";

        let (summary, cause) = match self {
            // A missing source file can have the same OS error as a missing
            // executable. Keep the guidance from acquisition or delivery intact.
            Self::Activation(error) => return error.to_string(),
            Self::Installation(error) => ("Could not read the WindShare installation.", error),
            Self::Launch(error) => ("Could not start WindShare.", error),
            Self::RuntimeLoad(error) => {
                let Some(cause) = error.source().and_then(|e| e.downcast_ref::<io::Error>()) else {
                    return format!("{LOAD_FAILED}\n{error}");
                };
                (LOAD_FAILED, cause)
            }
        };
        let advice = if installation::needs_repair(cause) {
            installation::REPAIR_MESSAGE
        } else {
            summary
        };
        format!("{advice}\n{cause}")
    }
}

#[cfg(windows)]
fn main() -> ExitCode {
    let startup = launch::inspect(env::args_os().skip(1));
    let diagnostic =
        matches!(&startup, StartupMode::Standard(args) if args.kind() == LaunchKind::Diagnostic);
    let result = env::current_exe()
        .map_err(BootstrapError::Launch)
        .and_then(|exe| {
            start(&exe, diagnostic, logging::start, || {
                share_target::handle_activation(localization::localize_failure)
            })
        });
    result.unwrap_or_else(|error| {
        let pid = std::process::id();
        let from_shell = matches!(startup, StartupMode::Dispatch { .. });
        let stage = error.stage();
        let message = error.message();
        eprintln!(
            "event=desktop.bootstrap_failed pid={pid} diagnostic={diagnostic} from_shell={from_shell} stage={stage} error={message:?}"
        );
        match startup {
            StartupMode::Dispatch { endpoint } => {
                // Explorer owns the failure dialog even if the pipe itself is unavailable.
                if let Err(failure) = dispatch::reject(&endpoint, message) {
                    eprintln!(
                        "event=desktop.dispatch_rejection_failed pid={pid} error={failure:#}"
                    );
                }
            }
            StartupMode::Standard(_) if !diagnostic => show_failure(&message),
            StartupMode::Standard(_) => {}
        }
        ExitCode::FAILURE
    })
}

#[cfg(windows)]
fn start<LogGuard>(
    executable: &Path,
    diagnostic: bool,
    start_logs: impl FnOnce() -> LogGuard,
    activate: impl FnOnce() -> anyhow::Result<Option<ExitCode>>,
) -> Result<ExitCode, BootstrapError> {
    type DesktopMain = unsafe extern "C" fn() -> i32;
    const ENTRY: &[u8] = b"WindShareDesktopMainV1\0";

    let entry =
        installation::entry_point(executable, diagnostic).map_err(BootstrapError::Installation)?;
    let payload = match entry {
        installation::EntryPoint::Runtime(payload) => payload,
        installation::EntryPoint::ShareTarget { owner } => {
            // This process owns acquisition on a separate MTA thread and exits
            // without loading the runtime. Keep its subscriber alive through handoff.
            let _logs = start_logs();
            if let Some(status) = activate().map_err(BootstrapError::Activation)? {
                return Ok(status);
            }
            Command::new(owner)
                .args(env::args_os().skip(1))
                .spawn()
                .map_err(BootstrapError::Launch)?;
            return Ok(ExitCode::SUCCESS);
        }
    };

    // The installed process itself owns the sockets, so path-scoped firewall
    // decisions survive a selector change. Keep the runtime mapped through exit
    // because GPUI and the Go host can still have worker threads.
    let path = payload.join("windshare_desktop.dll");
    // SAFETY: Setup installs the runtime at this absolute path and its entry
    // point takes no arguments. It is invoked once on the main thread.
    unsafe {
        let runtime = ManuallyDrop::new(Library::new(&path).map_err(BootstrapError::RuntimeLoad)?);
        let main = runtime
            .get::<DesktopMain>(ENTRY)
            .map_err(BootstrapError::RuntimeLoad)?;
        Ok(if main() == 0 {
            ExitCode::SUCCESS
        } else {
            ExitCode::FAILURE
        })
    }
}
