#![cfg_attr(windows, windows_subsystem = "windows")]

#[cfg(windows)]
use std::{
    env, io,
    process::{Command, ExitCode},
    thread,
    time::{Duration, Instant},
};

#[cfg(windows)]
fn diagnostic(mut command: Command) -> io::Result<ExitCode> {
    const TIMEOUT: Duration = Duration::from_secs(60);
    const POLL: Duration = Duration::from_millis(50);

    // A broken native host can hang before the control socket and its timeouts exist.
    // Only a child created for this headless probe may be stopped by Setup.
    let mut child = command.spawn()?;
    let started = Instant::now();
    loop {
        if let Some(status) = child.try_wait()? {
            return Ok(if status.success() {
                ExitCode::SUCCESS
            } else {
                ExitCode::FAILURE
            });
        }
        if started.elapsed() >= TIMEOUT {
            child.kill()?;
            child.wait()?;
            return Err(io::ErrorKind::TimedOut.into());
        }
        thread::sleep(POLL);
    }
}

#[cfg(windows)]
fn launch(probe: bool) -> io::Result<ExitCode> {
    use windshare_activation::windows::{TaskbarIdentity, installation::active_payload};

    let executable = env::current_exe()?;
    let root = executable.parent().ok_or(io::ErrorKind::InvalidInput)?;
    // Setup runs the staged launcher beside its own application before publishing it.
    // The installed shortcut always resolves through the stable selector.
    let payload = if probe
        && executable
            .file_name()
            .is_some_and(|name| name == "windshare-launcher.exe")
    {
        root.to_owned()
    } else {
        active_payload(root)?
    };
    let mut app = Command::new(payload.join("windshare.exe"));
    app.args(env::args_os().skip(1));
    if probe {
        return diagnostic(app);
    }
    let child = app.spawn()?;
    if let Some(identity) = TaskbarIdentity::INSTALLED
        && let Err(error) = identity.associate_launcher(&child)
    {
        // The child already owns startup. A Shell failure must not offer to reinstall.
        eprintln!(
            "event=launcher.taskbar_identity_failed child={} error={error}",
            child.id()
        );
    }
    Ok(ExitCode::SUCCESS)
}

#[cfg(windows)]
fn main() -> ExitCode {
    let probe = env::args_os()
        .nth(1)
        .is_some_and(|arg| arg == "--host-check" || arg == "--identity-check");
    launch(probe).unwrap_or_else(|error| {
        if !probe {
            windshare_activation::windows::show_failure(&format!(
                "Could not start WindShare. Run Setup to repair the installation.\n{error}"
            ));
        }
        ExitCode::FAILURE
    })
}

#[cfg(not(windows))]
fn main() {}
