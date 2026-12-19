use super::spawn_failure_dialog_with;
use std::{
    ffi::{OsStr, OsString},
    fs,
    io::{self, Write},
    os::unix::{ffi::OsStringExt, fs::PermissionsExt},
    path::{Path, PathBuf},
    process::{Child, Command, Stdio},
    time::{Duration, Instant},
};

const FAST_RETURN_BUDGET: Duration = Duration::from_secs(2);
const OUTPUT_WAIT_TIMEOUT: Duration = Duration::from_secs(2);
const POLL_INTERVAL: Duration = Duration::from_millis(10);
const EXECUTABLE_MODE: u32 = 0o755;

struct ReapOnDrop(Child);

impl Drop for ReapOnDrop {
    fn drop(&mut self) {
        let _ = self.0.kill();
        let _ = self.0.wait();
    }
}

#[test]
fn helper_search_ignores_working_directory_entries_and_preserves_absolute_order() {
    let path = OsStr::new(":/home/user/.local/bin:.:bin::../tools:/usr/bin:");
    let paths: Vec<_> = super::helper_paths("zenity", Some(path)).collect();
    assert_eq!(
        paths,
        [
            Path::new("/home/user/.local/bin/zenity"),
            Path::new("/usr/bin/zenity"),
        ]
    );
    assert!(super::helper_paths("zenity", None).next().is_none());
}

#[test]
fn spawn_failure_dialog_returns_without_blocking_when_dialog_helper_stays_open() {
    let dir = tempfile::tempdir().unwrap();
    let args_file = dir.path().join("zenity-args.txt");
    write_recording_helper(&dir.path().join("zenity"), &args_file, true);

    let started = Instant::now();
    let mut dialog = ReapOnDrop(expect_spawned(
        spawn_failure_dialog_with(
            "-bad & <text>",
            true,
            Some("ubuntu:GNOME"),
            Some(dir.path().as_os_str()),
        ),
        "zenity helper should spawn",
        dir.path().as_os_str(),
    ));
    assert!(
        started.elapsed() < FAST_RETURN_BUDGET,
        "spawn_failure_dialog blocked waiting for modal helper: {:?}",
        started.elapsed()
    );

    let pid = dialog.0.id();
    for fd in 0..=2 {
        let target = fs::read_link(format!("/proc/{pid}/fd/{fd}")).unwrap();
        assert_eq!(target, Path::new("/dev/null"));
    }

    let recorded = wait_for_file(&args_file, OUTPUT_WAIT_TIMEOUT);
    let lines: Vec<&str> = recorded.lines().collect();
    assert_eq!(
        lines,
        vec![
            "--error",
            "--no-markup",
            "--title=WindShare",
            "--text=-bad & <text>",
        ]
    );
    assert!(
        dialog.0.try_wait().unwrap().is_none(),
        "dialog helper should stay open until dismissed or terminated"
    );
}

#[test]
fn spawn_failure_dialog_falls_back_to_next_helper_when_execve_fails() {
    let dir = tempfile::tempdir().unwrap();
    write_executable(
        &dir.path().join("zenity"),
        "#!/nonexistent-windshare-test-interpreter\n",
    );
    let args_file = dir.path().join("kdialog-args.txt");
    write_recording_helper(&dir.path().join("kdialog"), &args_file, false);

    let started = Instant::now();
    let mut child = expect_spawned(
        spawn_failure_dialog_with(
            "launch failed",
            true,
            Some("ubuntu:GNOME"),
            Some(dir.path().as_os_str()),
        ),
        "kdialog fallback should spawn",
        dir.path().as_os_str(),
    );
    assert!(
        started.elapsed() < FAST_RETURN_BUDGET,
        "fallback took too long after execve failure: {:?}",
        started.elapsed()
    );

    let recorded = wait_for_file(&args_file, OUTPUT_WAIT_TIMEOUT);
    let lines: Vec<&str> = recorded.lines().collect();
    assert_eq!(lines, vec!["--title=WindShare", "--error=launch failed"]);
    let status = child.wait().unwrap();
    assert!(status.success());
}

#[test]
fn spawn_failure_dialog_tries_later_paths_before_switching_helpers() {
    let first = tempfile::tempdir().unwrap();
    let second = tempfile::tempdir().unwrap();
    write_executable(
        &first.path().join("zenity"),
        "#!/nonexistent-windshare-test-interpreter\n",
    );
    write_executable(&first.path().join("kdialog"), "#!/bin/sh\nexit 1\n");
    write_executable(&second.path().join("zenity"), "#!/bin/sh\nexit 0\n");
    let path = std::env::join_paths([first.path(), second.path()]).unwrap();

    let mut child = expect_spawned(
        spawn_failure_dialog_with("launch failed", true, Some("GNOME"), Some(&path)),
        "working zenity should spawn",
        &path,
    );
    assert!(child.wait().unwrap().success());
}

#[test]
fn spawn_failure_dialog_skips_helpers_without_graphical_session() {
    let dir = tempfile::tempdir().unwrap();
    let marker = dir.path().join("unexpected-run.txt");
    write_recording_helper(&dir.path().join("zenity"), &marker, false);

    let child = spawn_failure_dialog_with(
        "launch failed",
        false,
        Some("ubuntu:GNOME"),
        Some(dir.path().as_os_str()),
    );
    assert!(child.unwrap().is_none());
    assert!(!marker.exists());

    for (wayland, x11) in [
        (None, None),
        (Some(""), None),
        (None, Some("")),
        (Some("   "), Some("\t ")),
    ] {
        assert!(
            !super::super::has_graphical_session_env(wayland.map(OsStr::new), x11.map(OsStr::new)),
            "blank display vars ({wayland:?}, {x11:?}) must not qualify as a graphical session"
        );
    }
    let non_utf8 = OsString::from_vec(vec![b'w', 0xff]);
    assert!(super::super::has_graphical_session_env(
        Some(OsStr::new("wayland-0")),
        None,
    ));
    assert!(super::super::has_graphical_session_env(
        None,
        Some(OsStr::new(":0")),
    ));
    assert!(super::super::has_graphical_session_env(
        Some(non_utf8.as_os_str()),
        None,
    ));
}

#[test]
fn spawn_failure_dialog_returns_none_when_no_helper_exists_in_path() {
    let dir = tempfile::tempdir().unwrap();
    let child = spawn_failure_dialog_with(
        "launch failed",
        true,
        Some("KDE"),
        Some(dir.path().as_os_str()),
    );
    assert!(child.unwrap().is_none());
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

fn expect_spawned(
    result: Result<Option<Child>, Vec<(PathBuf, io::Error)>>,
    context: &str,
    search_path: &OsStr,
) -> Child {
    match result {
        Ok(Some(child)) => child,
        Ok(None) => panic!(
            "{context}, but no executable helper was found in {}",
            search_path.to_string_lossy()
        ),
        Err(failures) => panic!("{context}, but spawn attempts failed: {failures:?}"),
    }
}

fn write_executable(path: &Path, content: &str) {
    // Write the script in a short-lived child process so the multithreaded test
    // binary never holds an open write descriptor to `path` that a sibling test's
    // `posix_spawn`/`fork` could inherit (closing only at `execve`) and fail this
    // test's `execve` with `ETXTBSY`.
    let mut writer = Command::new("/bin/sh")
        .args(["-c", "cat > \"$1\"", "sh"])
        .arg(path)
        .stdin(Stdio::piped())
        .spawn()
        .expect("spawn helper script writer");
    writer
        .stdin
        .take()
        .expect("writer stdin pipe")
        .write_all(content.as_bytes())
        .expect("write helper script");
    let status = writer.wait().expect("wait for helper script writer");
    assert!(status.success(), "helper script writer failed: {status}");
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
