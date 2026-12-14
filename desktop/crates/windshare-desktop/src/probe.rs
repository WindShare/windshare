#![cfg_attr(windows, windows_subsystem = "windows")]

#[cfg(windows)]
#[path = "probe/explorer.rs"]
mod explorer;
#[cfg(windows)]
#[path = "probe/identity.rs"]
mod identity;

#[cfg(windows)]
use std::{
    env, io,
    process::{self, Command},
    thread,
    time::{Duration, Instant},
};

#[cfg(windows)]
fn wait_for_diagnostic(mut child: process::Child, timeout: Duration) -> io::Result<i32> {
    const POLL: Duration = Duration::from_millis(50);

    // Native initialization can hang before any application timeout exists.
    // Only a child created for this headless probe may be stopped by Setup.
    let started = Instant::now();
    loop {
        if let Some(status) = child.try_wait()? {
            return Ok(status.code().unwrap_or(1));
        }
        if started.elapsed() >= timeout {
            child.kill()?;
            child.wait()?;
            return Err(io::Error::from_raw_os_error(
                windows::Win32::Foundation::ERROR_TIMEOUT.0.cast_signed(),
            ));
        }
        thread::sleep(POLL);
    }
}

#[cfg(windows)]
fn run() -> io::Result<i32> {
    const APP_TIMEOUT: Duration = Duration::from_secs(60);
    const SHELL_TIMEOUT: Duration = Duration::from_secs(10);
    const SHELL_WORKER: &str = "--shell-worker";

    let executable = env::current_exe()?;
    let args: Vec<_> = env::args_os().skip(1).collect();
    match args.as_slice() {
        [flag] if flag == "--host-check" || flag == "--identity-check" => wait_for_diagnostic(
            Command::new(executable.with_file_name("windshare.exe"))
                .arg(flag)
                .spawn()?,
            APP_TIMEOUT,
        ),
        [flag, expected] if flag == "--shortcut-identity" => {
            let launcher =
                windshare_activation::windows::installation::application_executable(&executable)?;
            identity::check(&launcher, expected)
        }
        [flag, clsid] if flag == "--shell-check" => wait_for_diagnostic(
            Command::new(executable)
                .arg(SHELL_WORKER)
                .arg(clsid)
                .spawn()?,
            SHELL_TIMEOUT,
        ),
        [flag, clsid] if flag == SHELL_WORKER => {
            let clsid = clsid.to_str().ok_or(io::ErrorKind::InvalidInput)?;
            explorer::check(&executable.with_file_name("windshare_shell.dll"), clsid)?;
            Ok(0)
        }
        _ => Err(io::ErrorKind::InvalidInput.into()),
    }
}

#[cfg(windows)]
fn main() {
    // Keep the loader error or COM HRESULT intact for Setup's child_exit field.
    let code = run().unwrap_or_else(|error| error.raw_os_error().filter(|&n| n != 0).unwrap_or(1));
    process::exit(code);
}

#[cfg(not(windows))]
fn main() -> std::process::ExitCode {
    eprintln!("windshare-probe requires Windows");
    std::process::ExitCode::FAILURE
}
