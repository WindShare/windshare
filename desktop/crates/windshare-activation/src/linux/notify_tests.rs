use super::{super::process::OrphanProcess, show_failure_with};
use std::{
    fs, io,
    os::unix::fs::PermissionsExt,
    path::{Path, PathBuf},
    time::{Duration, Instant},
};

const FAST_RETURN_BUDGET: Duration = Duration::from_secs(2);
const OUTPUT_WAIT_TIMEOUT: Duration = Duration::from_secs(2);
const POLL_INTERVAL: Duration = Duration::from_millis(10);
const EXECUTABLE_MODE: u32 = 0o755;

struct TerminateOnDrop(OrphanProcess);

impl Drop for TerminateOnDrop {
    fn drop(&mut self) {
        let _ = self.0.terminate();
    }
}

#[test]
fn show_failure_returns_without_blocking_when_dialog_helper_stays_open() {
    let dir = tempfile::tempdir().unwrap();
    let args_file = dir.path().join("zenity-args.txt");
    write_recording_helper(&dir.path().join("zenity"), &args_file, true);

    let started = Instant::now();
    let orphan = TerminateOnDrop(
        show_failure_with(
            "-bad & <text>",
            true,
            Some("ubuntu:GNOME"),
            Some(dir.path().as_os_str()),
        )
        .expect("zenity helper should spawn"),
    );
    assert!(
        started.elapsed() < FAST_RETURN_BUDGET,
        "show_failure blocked waiting for modal helper: {:?}",
        started.elapsed()
    );
    assert_not_direct_child(orphan.0.pid());

    let recorded = wait_for_file(&args_file, OUTPUT_WAIT_TIMEOUT);
    let lines: Vec<&str> = recorded.lines().collect();
    assert_eq!(
        lines,
        vec![
            "--error",
            "--no-wrap",
            "--no-markup",
            "--title=WindShare",
            "--text=-bad & <text>",
        ]
    );
    assert!(
        orphan.0.terminate().unwrap(),
        "detached dialog helper should still be running until dismissed or terminated"
    );
}

#[test]
fn show_failure_falls_back_to_next_helper_when_execve_fails() {
    let dir = tempfile::tempdir().unwrap();
    write_executable(
        &dir.path().join("zenity"),
        "#!/nonexistent-windshare-test-interpreter\n",
    );
    let args_file = dir.path().join("kdialog-args.txt");
    write_recording_helper(&dir.path().join("kdialog"), &args_file, false);

    let started = Instant::now();
    let orphan = show_failure_with(
        "launch failed",
        true,
        Some("ubuntu:GNOME"),
        Some(dir.path().as_os_str()),
    );
    assert!(orphan.is_some(), "kdialog fallback should spawn");
    assert!(
        started.elapsed() < FAST_RETURN_BUDGET,
        "fallback took too long after execve failure: {:?}",
        started.elapsed()
    );

    let recorded = wait_for_file(&args_file, OUTPUT_WAIT_TIMEOUT);
    let lines: Vec<&str> = recorded.lines().collect();
    assert_eq!(lines, vec!["--title=WindShare", "--error=launch failed"]);
}

#[test]
fn show_failure_skips_helpers_without_graphical_session() {
    let dir = tempfile::tempdir().unwrap();
    let marker = dir.path().join("unexpected-run.txt");
    write_recording_helper(&dir.path().join("zenity"), &marker, false);

    let orphan = show_failure_with(
        "launch failed",
        false,
        Some("ubuntu:GNOME"),
        Some(dir.path().as_os_str()),
    );
    assert!(orphan.is_none());
    assert!(!marker.exists());
}

#[test]
fn show_failure_returns_none_when_no_helper_exists_in_path() {
    let dir = tempfile::tempdir().unwrap();
    let orphan = show_failure_with(
        "launch failed",
        true,
        Some("KDE"),
        Some(dir.path().as_os_str()),
    );
    assert!(orphan.is_none());
}

fn write_recording_helper(script_path: &Path, output_file: &Path, stay_open: bool) {
    let tmp_file = PathBuf::from(format!("{}.tmp", output_file.display()));
    let tmp_quoted = shell_single_quote(&tmp_file.display().to_string());
    let out_quoted = shell_single_quote(&output_file.display().to_string());
    let tail = if stay_open { "exec sleep 30\n" } else { "" };
    let body = format!(
        "#!/bin/sh\nprintf '%s\\n' \"$@\" > {tmp_quoted}\nmv {tmp_quoted} {out_quoted}\n{tail}"
    );
    write_executable(script_path, &body);
}

fn write_executable(path: &Path, content: &str) {
    fs::write(path, content).unwrap();
    fs::set_permissions(path, fs::Permissions::from_mode(EXECUTABLE_MODE)).unwrap();
}

fn shell_single_quote(value: &str) -> String {
    format!("'{}'", value.replace('\'', "'\\''"))
}

fn wait_for_file(path: &Path, timeout: Duration) -> String {
    let deadline = Instant::now() + timeout;
    while Instant::now() < deadline {
        if let Ok(content) = fs::read_to_string(path) {
            return content;
        }
        std::thread::sleep(POLL_INTERVAL);
    }
    panic!("timed out waiting for {}", path.display());
}

fn assert_not_direct_child(pid: u32) {
    let raw_pid = i32::try_from(pid).unwrap();
    let mut status = 0_i32;
    // SAFETY: `waitpid` with `WNOHANG` probes direct-child status without blocking.
    let rc = unsafe { libc::waitpid(raw_pid, &raw mut status, libc::WNOHANG) };
    assert_eq!(rc, -1, "orphan pid {pid} should not be our direct child");
    assert_eq!(
        io::Error::last_os_error().raw_os_error(),
        Some(libc::ECHILD)
    );
}
