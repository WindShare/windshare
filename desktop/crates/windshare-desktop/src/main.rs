#![cfg_attr(all(windows, not(test)), windows_subsystem = "windows")]

fn main() -> std::process::ExitCode {
    windshare_desktop::run_desktop()
}
