// The selector can change independently of the bootstrap executable. Keep the
// boundary to a single versioned symbol and a process status, with no Rust-owned
// allocations or unwinding crossing the module boundary.
#[cfg(windows)]
#[unsafe(no_mangle)]
pub extern "C" fn WindShareDesktopMainV1() -> i32 {
    match std::panic::catch_unwind(windshare_desktop::run_desktop) {
        Ok(status) if status == std::process::ExitCode::SUCCESS => 0,
        _ => 1,
    }
}
