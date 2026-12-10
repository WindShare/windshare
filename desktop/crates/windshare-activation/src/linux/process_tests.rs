use super::{OrphanProcess, spawn_orphan};
use crate::{Activation, EntrySource, ShareIntent};
use std::{
    ffi::OsString,
    fs, io,
    os::{
        fd::AsRawFd,
        unix::{ffi::OsStrExt, fs::PermissionsExt},
    },
    path::{Path, PathBuf},
    time::{Duration, Instant},
};

const FAST_FAILURE_BUDGET: Duration = Duration::from_secs(2);
const EXIT_WAIT_TIMEOUT: Duration = Duration::from_secs(2);
const REAP_POLL_INTERVAL: Duration = Duration::from_millis(5);
const EXECUTABLE_MODE: u32 = 0o755;
const NON_EXECUTABLE_MODE: u32 = 0o644;

#[test]
fn spawn_orphan_reports_missing_executable_immediately() {
    let dir = tempfile::tempdir().unwrap();
    let missing = dir.path().join("does-not-exist");
    let started = Instant::now();
    let error = spawn_orphan(&missing, &[], &[]).err().unwrap();
    assert_eq!(error.kind(), io::ErrorKind::NotFound);
    assert!(
        started.elapsed() < FAST_FAILURE_BUDGET,
        "missing binary took too long: {:?}",
        started.elapsed()
    );
}

#[test]
fn spawn_orphan_reports_non_executable_file_immediately() {
    let dir = tempfile::tempdir().unwrap();
    let file = dir.path().join("plain-file");
    fs::write(&file, b"not executable").unwrap();
    fs::set_permissions(&file, fs::Permissions::from_mode(NON_EXECUTABLE_MODE)).unwrap();

    let started = Instant::now();
    let error = spawn_orphan(&file, &[], &[]).err().unwrap();
    assert_eq!(error.kind(), io::ErrorKind::PermissionDenied);
    assert!(
        started.elapsed() < FAST_FAILURE_BUDGET,
        "non-executable file took too long: {:?}",
        started.elapsed()
    );
}

#[test]
fn spawn_orphan_reports_missing_script_interpreter_immediately() {
    let dir = tempfile::tempdir().unwrap();
    let script = write_broken_shebang_script(dir.path());

    let started = Instant::now();
    let error = spawn_orphan(&script, &[], &[]).err().unwrap();
    assert_eq!(error.kind(), io::ErrorKind::NotFound);
    assert!(
        started.elapsed() < FAST_FAILURE_BUDGET,
        "broken shebang took too long: {:?}",
        started.elapsed()
    );
}

#[test]
fn spawn_orphan_rejects_nul_bytes_in_path_and_args() {
    let bad_path = PathBuf::from(OsString::from("bad\0path"));
    let path_error = spawn_orphan(&bad_path, &[], &[]).err().unwrap();
    assert_eq!(path_error.kind(), io::ErrorKind::InvalidInput);

    let true_bin = find_system_binary("true");
    let arg_error = spawn_orphan(&true_bin, &["bad\0arg"], &[]).err().unwrap();
    assert_eq!(arg_error.kind(), io::ErrorKind::InvalidInput);
}

#[test]
fn spawn_orphan_detaches_session_strips_env_redirects_stdio_and_terminates_cleanly() {
    let sleep_bin = find_system_binary("sleep");
    let (removed_key, preserved_key) = select_env_keys_for_test();
    let remove_list: Vec<&str> = removed_key.as_deref().into_iter().collect();

    let orphan = TerminateOnDrop(spawn_orphan(&sleep_bin, &["30"], &remove_list).unwrap());
    let pid = orphan.0.pid();
    assert!(pid > 0);
    assert_ne!(pid, std::process::id());
    assert!(
        orphan.0.pidfd.is_some(),
        "Linux kernel should supply a pidfd for race-free orphan termination"
    );

    // Intermediate helper was reaped before `spawn_orphan` returned, so the grandchild
    // is already detached from our process and cannot be waited on as our child.
    assert_not_direct_child(pid);

    let (_, caller_session_id) = read_proc_parent_and_session(std::process::id());
    let (parent_pid, session_id) = read_proc_parent_and_session(pid);
    assert_ne!(parent_pid, std::process::id());
    assert_ne!(
        session_id, caller_session_id,
        "orphan should be detached from the caller's session"
    );
    assert_ne!(
        session_id, pid,
        "double-forked orphan should not be a session leader"
    );

    for fd in 0..=2 {
        let target = fs::read_link(format!("/proc/{pid}/fd/{fd}")).unwrap();
        assert_eq!(target, Path::new("/dev/null"));
    }

    let cmdline = fs::read(format!("/proc/{pid}/cmdline")).unwrap();
    let argv: Vec<&[u8]> = cmdline
        .split(|&byte| byte == 0)
        .filter(|part| !part.is_empty())
        .collect();
    assert_eq!(argv, vec![sleep_bin.as_os_str().as_bytes(), b"30"]);

    let environ = read_proc_env_keys(pid);
    if let Some(removed) = removed_key {
        assert!(
            !environ.iter().any(|key| key == &removed),
            "removed env key {removed} leaked into orphan"
        );
    }
    if let Some(preserved) = preserved_key {
        assert!(
            environ.iter().any(|key| key == &preserved),
            "unrelated env key {preserved} was unexpectedly stripped"
        );
    }

    assert!(
        orphan.0.terminate().unwrap(),
        "terminate should signal a live orphan via pidfd"
    );
    wait_for_orphan_reaped(&orphan.0, EXIT_WAIT_TIMEOUT);
    assert!(
        !orphan.0.terminate().unwrap(),
        "terminate must return false once the orphan is reaped instead of signaling a raw pid"
    );
}

#[test]
fn orphan_terminate_without_pidfd_never_falls_back_to_raw_kill() {
    let orphan = OrphanProcess {
        pid: std::process::id(),
        pidfd: None,
    };
    assert!(!orphan.terminate().unwrap());
}

struct TerminateOnDrop(OrphanProcess);

impl Drop for TerminateOnDrop {
    fn drop(&mut self) {
        let _ = self.0.terminate();
    }
}

#[test]
fn orphan_terminate_returns_false_after_short_lived_orphan_exits() {
    let true_bin = find_system_binary("true");
    let orphan = spawn_orphan(&true_bin, &[], &[]).unwrap();
    assert!(orphan.pidfd.is_some());

    wait_for_orphan_reaped(&orphan, EXIT_WAIT_TIMEOUT);
    assert_not_direct_child(orphan.pid());
    assert!(!orphan.terminate().unwrap());
}

#[test]
fn from_shell_in_scope_fails_fast_when_execve_fails() {
    let dir = tempfile::tempdir().unwrap();
    let scope = super::super::Scope::in_dir(dir.path().to_path_buf(), "execfail").unwrap();
    let script = write_broken_shebang_script(dir.path());
    let activation = Activation::ShareSelection(ShareIntent::new(
        EntrySource::FileManager,
        vec![dir.path().to_path_buf()],
    ));

    let started = Instant::now();
    let error = super::super::dispatch::from_shell_in_scope(&scope, &script, &activation, None)
        .unwrap_err();
    assert!(
        started.elapsed() < FAST_FAILURE_BUDGET,
        "from_shell_in_scope blind-waited on execve failure: {:?}",
        started.elapsed()
    );
    let message = format!("{error:#}");
    assert!(
        !message.contains("Timed out"),
        "expected immediate exec error rather than receipt timeout, got: {message}"
    );
}

fn write_broken_shebang_script(dir: &Path) -> PathBuf {
    let script = dir.join("broken-shebang.sh");
    fs::write(&script, b"#!/nonexistent-windshare-test-interpreter\n").unwrap();
    fs::set_permissions(&script, fs::Permissions::from_mode(EXECUTABLE_MODE)).unwrap();
    script
}

fn find_system_binary(name: &str) -> PathBuf {
    for dir in ["/bin", "/usr/bin"] {
        let candidate = Path::new(dir).join(name);
        if candidate.is_file() {
            return candidate;
        }
    }
    if let Some(path_var) = std::env::var_os("PATH") {
        for dir in std::env::split_paths(&path_var) {
            let candidate = dir.join(name);
            if candidate.is_file() {
                return candidate;
            }
        }
    }
    panic!("could not locate system binary `{name}`");
}

fn select_env_keys_for_test() -> (Option<String>, Option<String>) {
    let mut keys = std::env::vars_os()
        .filter_map(|(key, _)| key.into_string().ok())
        .filter(|key| !key.is_empty());
    let removed = keys.next();
    let preserved = keys.next();
    (removed, preserved)
}

fn read_proc_parent_and_session(pid: u32) -> (u32, u32) {
    let stat = fs::read_to_string(format!("/proc/{pid}/stat")).unwrap();
    let after_comm = stat.rsplit_once(") ").unwrap().1;
    let fields: Vec<&str> = after_comm.split_whitespace().collect();
    // Fields after `(comm)`: 0=state, 1=ppid, 2=pgrp, 3=session.
    let parent_pid = fields[1].parse::<u32>().unwrap();
    let session_id = fields[3].parse::<u32>().unwrap();
    (parent_pid, session_id)
}

fn read_proc_env_keys(pid: u32) -> Vec<String> {
    let raw = fs::read(format!("/proc/{pid}/environ")).unwrap();
    raw.split(|&byte| byte == 0)
        .filter_map(|entry| {
            let split = entry.iter().position(|&byte| byte == b'=')?;
            std::str::from_utf8(&entry[..split]).ok().map(str::to_owned)
        })
        .collect()
}

fn assert_not_direct_child(pid: u32) {
    let raw_pid = i32::try_from(pid).unwrap();
    let mut status = 0_i32;
    // SAFETY: `waitpid` with `WNOHANG` checks direct-child status without blocking.
    let rc = unsafe { libc::waitpid(raw_pid, &raw mut status, libc::WNOHANG) };
    assert_eq!(rc, -1, "orphan pid {pid} should not be our direct child");
    assert_eq!(
        io::Error::last_os_error().raw_os_error(),
        Some(libc::ECHILD)
    );
}

fn wait_for_orphan_reaped(orphan: &OrphanProcess, timeout: Duration) {
    let pidfd = orphan.pidfd.as_ref().expect("pidfd required").as_raw_fd();
    let deadline = Instant::now() + timeout;

    // First wait for exit readiness on the pidfd.
    let mut pollfd = libc::pollfd {
        fd: pidfd,
        events: libc::POLLIN,
        revents: 0,
    };
    loop {
        let remaining = deadline
            .checked_duration_since(Instant::now())
            .expect("orphan did not exit before timeout");
        let timeout_ms = i32::try_from(remaining.as_millis().max(1)).unwrap_or(i32::MAX);
        // SAFETY: `pollfd` is a valid single-element buffer for `poll`.
        let rc = unsafe { libc::poll(&raw mut pollfd, 1, timeout_ms) };
        if rc > 0 {
            break;
        }
        assert!(
            rc < 0 && io::Error::last_os_error().kind() == io::ErrorKind::Interrupted,
            "pidfd poll failed or timed out"
        );
    }

    // `POLLIN` fires as soon as the process enters zombie state; wait briefly for
    // PID 1 / subreaper to finish reaping it so signal 0 returns `ESRCH`.
    while Instant::now() < deadline {
        // SAFETY: `pidfd` is valid and signal 0 only probes process liveness.
        let rc = unsafe {
            libc::syscall(
                libc::SYS_pidfd_send_signal,
                pidfd,
                0_i32,
                std::ptr::null::<libc::siginfo_t>(),
                0_u32,
            )
        };
        if rc != 0 && io::Error::last_os_error().raw_os_error() == Some(libc::ESRCH) {
            return;
        }
        std::thread::sleep(REAP_POLL_INTERVAL);
    }
    panic!("orphan pid {} was not reaped before timeout", orphan.pid());
}
