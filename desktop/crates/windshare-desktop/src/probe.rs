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
fn main() -> ExitCode {
    let Some(flag) = env::args_os()
        .nth(1)
        .filter(|arg| arg == "--host-check" || arg == "--identity-check")
    else {
        return ExitCode::FAILURE;
    };
    let Ok(mut executable) = env::current_exe() else {
        return ExitCode::FAILURE;
    };
    executable.set_file_name("windshare.exe");
    let mut command = Command::new(executable);
    command.arg(flag);
    diagnostic(command).unwrap_or(ExitCode::FAILURE)
}

#[cfg(not(windows))]
fn main() {}
