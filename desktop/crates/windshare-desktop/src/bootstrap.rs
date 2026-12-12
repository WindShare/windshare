#![cfg_attr(all(windows, not(test)), windows_subsystem = "windows")]

#[cfg(windows)]
use gpui as _; // Retain GPUI's Windows manifest on the process image.
#[cfg(windows)]
use libloading::Library;
#[cfg(windows)]
use std::{
    env, io,
    mem::ManuallyDrop,
    process::{Command, ExitCode},
};
#[cfg(windows)]
use windshare_activation::{
    launch::{self, LaunchKind, StartupMode},
    windows::{dispatch, installation, share_target, show_failure},
};

#[cfg(not(windows))]
fn main() {}

#[cfg(windows)]
fn main() -> ExitCode {
    let startup = launch::inspect(env::args_os().skip(1));
    let diagnostic =
        matches!(&startup, StartupMode::Standard(args) if args.kind() == LaunchKind::Diagnostic);
    start(diagnostic).unwrap_or_else(|error| {
        let pid = std::process::id();
        let from_shell = matches!(startup, StartupMode::Dispatch { .. });
        eprintln!(
            "event=desktop.bootstrap_failed pid={pid} diagnostic={diagnostic} from_shell={from_shell} error={error}"
        );
        let message = format!("{}\n{error}", installation::REPAIR_MESSAGE);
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
fn start(diagnostic: bool) -> io::Result<ExitCode> {
    type DesktopMain = unsafe extern "C" fn() -> i32;
    const ENTRY: &[u8] = b"WindShareDesktopMainV1\0";

    let executable = env::current_exe()?;
    let payload = match installation::entry_point(&executable, diagnostic)? {
        installation::EntryPoint::Runtime(payload) => payload,
        installation::EntryPoint::ShareTarget { owner } => {
            // Windows Share delivers its operation to the registered version's
            // process. Acquire it there before handing off to the stable owner.
            if !share_target::handle_activation().map_err(io::Error::other)? {
                Command::new(owner).args(env::args_os().skip(1)).spawn()?;
            }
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
        let runtime = ManuallyDrop::new(Library::new(&path).map_err(io::Error::other)?);
        let main = runtime
            .get::<DesktopMain>(ENTRY)
            .map_err(io::Error::other)?;
        Ok(if main() == 0 {
            ExitCode::SUCCESS
        } else {
            ExitCode::FAILURE
        })
    }
}
