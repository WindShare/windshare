#![cfg_attr(all(windows, not(test)), windows_subsystem = "windows")]

#[cfg(all(windows, feature = "windows-installer"))]
mod bootstrap;

#[cfg(all(windows, feature = "windows-installer"))]
fn main() -> std::process::ExitCode {
    bootstrap::run()
}

#[cfg(not(all(windows, feature = "windows-installer")))]
fn main() -> std::process::ExitCode {
    windshare_desktop::run_desktop()
}
