//! Single-threaded self-detachment for Linux `--dispatch` handoff processes.
//!
//! Detaching inside the freshly started `windshare --dispatch` process—before any
//! background threads such as async logging are created—eliminates `fork()` inside
//! multithreaded file-manager hosts (such as GNOME Nautilus) while keeping the host's
//! direct child short-lived and synchronously reapable.

use std::{fs, io};

#[cfg(test)]
#[path = "process_tests.rs"]
mod tests;

const PROC_SELF_STATUS: &str = "/proc/self/status";

/// Detaches the current single-threaded process into a background child adopted by
/// PID 1 / the user subreaper.
///
/// The original parent process terminates immediately via `_exit(0)` so the invoking
/// file manager can reap its direct child without blocking. Only the detached child
/// returns `Ok(())`, running in a new session detached from the caller.
///
/// Callers must redirect stdio to `/dev/null` via [`redirect_stdio_null`] once any
/// handoff descriptors are closed so descriptor redirection can never clobber an open
/// IPC socket if the invoker launched with closed standard streams.
///
/// # Errors
/// Returns an error if background threads are already running or if `fork(2)` fails.
/// On error no background child is created and the caller remains in the parent.
pub(super) fn detach_current_process() -> io::Result<()> {
    ensure_single_threaded()?;

    // Start a new session before `fork()` when possible so the surviving background
    // child is neither in the invoker's session nor a session leader itself.
    // SAFETY: `setsid(2)` takes no arguments and is safe in a single-threaded process.
    let created_session = unsafe { libc::setsid() } >= 0;

    // SAFETY: `ensure_single_threaded()` verified no background threads exist yet.
    // The parent terminates immediately with `_exit(0)` so buffered stdio and
    // destructors run only in the surviving detached child.
    let child_pid = unsafe { libc::fork() };
    if child_pid < 0 {
        return Err(io::Error::last_os_error());
    }
    if child_pid > 0 {
        // SAFETY: Immediate exit avoids double-flushing inherited buffers.
        unsafe { libc::_exit(0) };
    }

    if !created_session {
        // The parent was already a process group leader (`setsid` returned `EPERM`);
        // the freshly forked child has a new PID and can now create its own session.
        // SAFETY: `setsid(2)` takes no arguments and is safe in the new child process.
        let _ = unsafe { libc::setsid() };
    }
    Ok(())
}

/// Redirects `stdin`, `stdout`, and `stderr` to `/dev/null` for a detached background
/// process so it holds no terminal or pipe descriptors from its invoker.
pub(super) fn redirect_stdio_null() {
    // SAFETY: `open`, `dup2`, and `close` operate on static `/dev/null` and standard fds.
    unsafe {
        let dev_null = libc::open(c"/dev/null".as_ptr(), libc::O_RDWR);
        if dev_null >= 0 {
            let _ = libc::dup2(dev_null, libc::STDIN_FILENO);
            let _ = libc::dup2(dev_null, libc::STDOUT_FILENO);
            let _ = libc::dup2(dev_null, libc::STDERR_FILENO);
            if dev_null > libc::STDERR_FILENO {
                libc::close(dev_null);
            }
        }
    }
}

fn ensure_single_threaded() -> io::Result<()> {
    let Ok(status) = fs::read_to_string(PROC_SELF_STATUS) else {
        // If `/proc` is hidden in a restricted sandbox, proceed rather than failing
        // unconditionally; the caller still enforces pre-thread launch ordering.
        return Ok(());
    };
    if let Some(threads) = parse_proc_thread_count(&status)
        && threads > 1
    {
        return Err(io::Error::other(format!(
            "cannot self-detach after background threads started (threads={threads})"
        )));
    }
    Ok(())
}

fn parse_proc_thread_count(status: &str) -> Option<usize> {
    status.lines().find_map(|line| {
        line.strip_prefix("Threads:")
            .and_then(|value| value.trim().parse::<usize>().ok())
    })
}
