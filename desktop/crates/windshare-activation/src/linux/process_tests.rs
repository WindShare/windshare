use super::{detach_current_process, parse_proc_thread_count};
use crate::{
    Activation, ActivationToken, DispatchAck, DispatchEnvelope, EntrySource, ShareIntent,
    linux::{
        Scope,
        dispatch::{
            from_shell_in_scope, from_shell_in_scope_with_timeout, receive_and_detach_with,
        },
    },
    transport::Channel,
    unix::socket::Listener,
};
use std::{
    fs, io,
    os::unix::fs::PermissionsExt,
    path::{Path, PathBuf},
    sync::{
        Arc,
        atomic::{AtomicBool, Ordering},
    },
    time::{Duration, Instant},
};

const FAST_FAILURE_BUDGET: Duration = Duration::from_secs(2);
const SHORT_TIMEOUT: Duration = Duration::from_millis(150);
const POLL_INTERVAL: Duration = Duration::from_millis(10);
const EXECUTABLE_MODE: u32 = 0o755;
const NON_EXECUTABLE_MODE: u32 = 0o644;

#[test]
fn parse_proc_thread_count_handles_single_multi_and_malformed_status() {
    assert_eq!(
        parse_proc_thread_count("Name:\twindshare\nState:\tR (running)\nThreads:\t1\nSigQ:\t0/1\n"),
        Some(1)
    );
    assert_eq!(parse_proc_thread_count("Threads:   4\n"), Some(4));
    assert_eq!(parse_proc_thread_count("Name:\twindshare\n"), None);
    assert_eq!(parse_proc_thread_count("Threads:\tnot-a-number\n"), None);
}

#[test]
fn detach_current_process_refuses_when_background_threads_exist() {
    let keep_alive = Arc::new(AtomicBool::new(true));
    let worker_flag = keep_alive.clone();
    let ready = Arc::new(AtomicBool::new(false));
    let worker_ready = ready.clone();
    let handle = std::thread::spawn(move || {
        worker_ready.store(true, Ordering::Release);
        while worker_flag.load(Ordering::Acquire) {
            std::thread::sleep(POLL_INTERVAL);
        }
    });
    while !ready.load(Ordering::Acquire) {
        std::thread::sleep(Duration::from_millis(1));
    }

    let error = detach_current_process().unwrap_err();
    keep_alive.store(false, Ordering::Release);
    handle.join().unwrap();
    assert!(
        error.to_string().contains("background threads"),
        "expected multithreaded refusal, got: {error}"
    );
}

#[test]
fn from_shell_in_scope_fails_fast_when_execve_fails() {
    let dir = tempfile::tempdir().unwrap();
    let scope = Scope::in_dir(dir.path().to_path_buf(), "execfail").unwrap();
    let activation = sample_activation(dir.path());

    let missing = dir.path().join("does-not-exist");
    assert_fast_launch_error(&scope, &missing, &activation);

    let non_exec = dir.path().join("plain-file");
    fs::write(&non_exec, b"not executable").unwrap();
    fs::set_permissions(&non_exec, fs::Permissions::from_mode(NON_EXECUTABLE_MODE)).unwrap();
    assert_fast_launch_error(&scope, &non_exec, &activation);

    let broken_shebang = write_broken_shebang_script(dir.path());
    assert_fast_launch_error(&scope, &broken_shebang, &activation);
}

#[test]
fn from_shell_in_scope_fails_fast_when_dispatcher_exits_before_connecting() {
    let dir = tempfile::tempdir().unwrap();
    let scope = Scope::in_dir(dir.path().to_path_buf(), "earlyexit").unwrap();
    let activation = sample_activation(dir.path());
    let pid_file = dir.path().join("early-exit.pid");
    let script = dir.path().join("early-exit.sh");
    let body = format!(
        "#!/bin/sh\necho $$ > {}\nexit 0\n",
        shell_single_quote(&pid_file.display().to_string())
    );
    write_executable(&script, &body);

    let started = Instant::now();
    let error = from_shell_in_scope(&scope, &script, &activation, None).unwrap_err();
    assert!(
        started.elapsed() < FAST_FAILURE_BUDGET,
        "from_shell_in_scope waited too long after early exit: {:?}",
        started.elapsed()
    );
    let message = format!("{error:#}");
    assert!(
        message.contains("exited before connecting"),
        "expected early-exit diagnostic, got: {message}"
    );
    let pid: u32 = fs::read_to_string(&pid_file)
        .unwrap()
        .trim()
        .parse()
        .unwrap();
    assert_not_direct_child(pid);
}

#[test]
fn from_shell_in_scope_terminates_and_reaps_hanging_dispatcher_on_timeout() {
    let dir = tempfile::tempdir().unwrap();
    let scope = Scope::in_dir(dir.path().to_path_buf(), "timeout").unwrap();
    let activation = sample_activation(dir.path());
    let pid_file = dir.path().join("hanging.pid");
    let script = dir.path().join("hang-dispatcher.sh");
    let body = format!(
        "#!/bin/sh\necho $$ > {}\nexec sleep 30\n",
        shell_single_quote(&pid_file.display().to_string())
    );
    write_executable(&script, &body);

    let started = Instant::now();
    let error = from_shell_in_scope_with_timeout(&scope, &script, &activation, None, SHORT_TIMEOUT)
        .unwrap_err();
    assert!(
        started.elapsed() < FAST_FAILURE_BUDGET,
        "timeout cleanup exceeded budget: {:?}",
        started.elapsed()
    );
    assert!(
        format!("{error:#}").contains("Timed out"),
        "expected timeout error, got: {error:#}"
    );

    if let Ok(raw_pid) = fs::read_to_string(&pid_file)
        && let Ok(pid) = raw_pid.trim().parse::<u32>()
    {
        assert_not_direct_child(pid);
        let raw = i32::try_from(pid).unwrap();
        // SAFETY: signal 0 only probes whether the killed direct child still exists.
        let rc = unsafe { libc::kill(raw, 0) };
        assert_eq!(rc, -1, "timed-out dispatcher pid {pid} should be dead");
        assert_eq!(io::Error::last_os_error().raw_os_error(), Some(libc::ESRCH));
    }
}

#[test]
fn receive_and_detach_sends_explicit_rejection_when_detach_or_validation_fails() {
    let dir = tempfile::tempdir().unwrap();
    let scope = Scope::in_dir(dir.path().to_path_buf(), "detachfail").unwrap();

    // Case 1: Detach fails -> receiver returns concrete detach reason via DispatchAck::Rejected.
    let endpoint = uuid::Uuid::new_v4().to_string();
    let listener = Listener::bind(&scope.dispatch_socket(&endpoint).unwrap()).unwrap();
    let envelope = DispatchEnvelope {
        activation: sample_activation(dir.path()),
        activation_token: ActivationToken::parse("tok-fail"),
    };
    let scope_clone = scope.clone();
    let receiver = std::thread::spawn(move || {
        receive_and_detach_with(&scope_clone, &endpoint, || {
            Err(io::Error::other("simulated fork failure"))
        })
    });
    let deadline = Instant::now() + FAST_FAILURE_BUDGET;
    let conn = listener.accept_until(deadline).unwrap().unwrap();
    conn.send(&envelope, deadline).unwrap();
    let ack: DispatchAck = conn.receive(deadline).unwrap();
    match ack {
        DispatchAck::Rejected(message) => {
            assert!(
                message.contains("simulated fork failure"),
                "expected detach reason in rejection, got: {message}"
            );
        }
        DispatchAck::Accepted => panic!("host must not receive Accepted when self-detach fails"),
    }
    let recv_err = receiver.join().unwrap().unwrap_err();
    assert!(recv_err.to_string().contains("simulated fork failure"));

    // Case 2: Invalid selection -> validation fails with explicit rejection before detach runs.
    let endpoint_invalid = uuid::Uuid::new_v4().to_string();
    let listener_invalid =
        Listener::bind(&scope.dispatch_socket(&endpoint_invalid).unwrap()).unwrap();
    let invalid_envelope = DispatchEnvelope {
        activation: Activation::ShareSelection(ShareIntent::new(
            EntrySource::FileManager,
            vec![PathBuf::from("relative-invalid-path")],
        )),
        activation_token: None,
    };
    let detach_called = Arc::new(AtomicBool::new(false));
    let detach_flag = detach_called.clone();
    let receiver = std::thread::spawn(move || {
        receive_and_detach_with(&scope, &endpoint_invalid, move || {
            detach_flag.store(true, Ordering::Release);
            Ok(())
        })
    });
    let deadline = Instant::now() + FAST_FAILURE_BUDGET;
    let conn = listener_invalid.accept_until(deadline).unwrap().unwrap();
    conn.send(&invalid_envelope, deadline).unwrap();
    let ack: DispatchAck = conn.receive(deadline).unwrap();
    match ack {
        DispatchAck::Rejected(message) => {
            assert!(
                message.contains("absolute"),
                "expected validation reason in rejection, got: {message}"
            );
        }
        DispatchAck::Accepted => panic!("invalid selection must not be accepted"),
    }
    assert!(receiver.join().unwrap().is_err());
    assert!(
        !detach_called.load(Ordering::Acquire),
        "detach must not run before selection validation succeeds"
    );
}

fn assert_fast_launch_error(scope: &Scope, executable: &Path, activation: &Activation) {
    let started = Instant::now();
    let error = from_shell_in_scope(scope, executable, activation, None).unwrap_err();
    assert!(
        started.elapsed() < FAST_FAILURE_BUDGET,
        "from_shell_in_scope blind-waited on launch failure ({}): {:?}",
        executable.display(),
        started.elapsed()
    );
    let message = format!("{error:#}");
    assert!(
        !message.contains("Timed out"),
        "expected immediate exec error rather than receipt timeout, got: {message}"
    );
}

fn sample_activation(dir: &Path) -> Activation {
    Activation::ShareSelection(ShareIntent::new(
        EntrySource::FileManager,
        vec![dir.to_path_buf()],
    ))
}

fn write_broken_shebang_script(dir: &Path) -> PathBuf {
    let script = dir.join("broken-shebang.sh");
    write_executable(&script, "#!/nonexistent-windshare-test-interpreter\n");
    script
}

fn write_executable(path: &Path, content: &str) {
    fs::write(path, content).unwrap();
    fs::set_permissions(path, fs::Permissions::from_mode(EXECUTABLE_MODE)).unwrap();
}

fn shell_single_quote(value: &str) -> String {
    format!("'{}'", value.replace('\'', "'\\''"))
}

fn assert_not_direct_child(pid: u32) {
    let raw_pid = i32::try_from(pid).unwrap();
    let mut status = 0_i32;
    // SAFETY: `waitpid` with `WNOHANG` checks direct-child status without blocking.
    let rc = unsafe { libc::waitpid(raw_pid, &raw mut status, libc::WNOHANG) };
    assert_eq!(rc, -1, "pid {pid} should not remain an unreaped child");
    assert_eq!(
        io::Error::last_os_error().raw_os_error(),
        Some(libc::ECHILD)
    );
}
