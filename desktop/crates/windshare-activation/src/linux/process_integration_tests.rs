//! Linux instance election and self-detachment require process isolation.
//!
//! Rust's default `libtest` runner spawns worker threads even under `--test-threads=1`,
//! which intentionally trips the single-thread guard in `detach_current_process`. Using
//! `harness = false` guarantees `Threads: 1` when this binary re-execs itself as a
//! `--dispatch <endpoint>` child process.

#[cfg(not(target_os = "linux"))]
fn main() {}

#[cfg(target_os = "linux")]
fn main() {
    linux::run();
}

#[cfg(target_os = "linux")]
mod linux {
    use std::{
        collections::HashMap,
        ffi::OsString,
        fs, io,
        os::unix::fs::PermissionsExt,
        path::{Path, PathBuf},
        process::Command,
        sync::mpsc,
        time::{Duration, Instant},
    };
    use windshare_activation::{
        Activation, ActivationToken, EntrySource, ForegroundPresentation, IntentId, Phase, Reply,
        Request, Scope, Server, ShareIntent, launch, linux as linux_activation,
    };

    const REPORT_ENV: &str = "WINDSHARE_TEST_SELF_DETACH_REPORT";
    const FORCE_PGRP_LEADER_ENV: &str = "WINDSHARE_TEST_FORCE_PGRP_LEADER";
    const COLD_START_OWNER_ENV: &str = "WINDSHARE_TEST_COLD_START_OWNER";
    const FORCE_MULTITHREADED_ENV: &str = "WINDSHARE_TEST_FORCE_MULTITHREADED";
    const RUNTIME_DIR_MODE: u32 = 0o700;
    const FAST_HANDOFF_BUDGET: Duration = Duration::from_secs(2);
    const DELIVERY_TIMEOUT: Duration = Duration::from_secs(3);
    const POLL_INTERVAL: Duration = Duration::from_millis(10);

    #[derive(Clone, Copy, PartialEq, Eq)]
    enum DriverMode {
        InstanceElection,
        WarmNormal,
        WarmPgrpLeader,
        ColdInPlaceOwner,
        MultithreadedReject,
    }

    impl DriverMode {
        const fn as_arg(self) -> &'static str {
            match self {
                Self::InstanceElection => "election",
                Self::WarmNormal => "normal",
                Self::WarmPgrpLeader => "pgrp-leader",
                Self::ColdInPlaceOwner => "cold-in-place",
                Self::MultithreadedReject => "multithreaded-reject",
            }
        }

        fn parse(value: &str) -> Self {
            match value {
                "election" => Self::InstanceElection,
                "normal" => Self::WarmNormal,
                "pgrp-leader" => Self::WarmPgrpLeader,
                "cold-in-place" => Self::ColdInPlaceOwner,
                "multithreaded-reject" => Self::MultithreadedReject,
                other => panic!("unexpected driver mode: {other}"),
            }
        }
    }

    pub fn run() {
        let arguments: Vec<OsString> = std::env::args_os().skip(1).collect();
        if let Some(endpoint) = launch::dispatch_endpoint(&arguments) {
            run_dispatch_child(&endpoint);
            return;
        }
        if let [flag, mode] = arguments.as_slice()
            && flag == "--driver-case"
        {
            run_driver_case(DriverMode::parse(&mode.to_string_lossy()));
            return;
        }
        if arguments.iter().any(|arg| arg == "--list") {
            println!("instance_election_is_exclusive_until_owner_drops: test");
            println!("from_shell_detaches_single_threaded_child: test");
            println!("from_shell_detaches_when_child_is_process_group_leader: test");
            println!("from_shell_detaches_and_claims_owner_in_place_on_cold_start: test");
            println!(
                "from_shell_surfaces_real_detach_rejection_from_multithreaded_dispatcher: test"
            );
            return;
        }
        run_case(DriverMode::InstanceElection);
        run_case(DriverMode::WarmNormal);
        run_case(DriverMode::WarmPgrpLeader);
        run_case(DriverMode::ColdInPlaceOwner);
        run_case(DriverMode::MultithreadedReject);
    }

    fn run_dispatch_child(endpoint: &str) {
        let report_path = PathBuf::from(std::env::var_os(REPORT_ENV).expect("report path env"));
        let parent_pid = std::process::id();
        if std::env::var_os(FORCE_MULTITHREADED_ENV).is_some() {
            write_report(&report_path, &format!("parent_pid={parent_pid}\n"));
            let (ready_tx, ready_rx) = mpsc::channel();
            let (stop_tx, stop_rx) = mpsc::channel();
            let worker = std::thread::spawn(move || {
                let _ = ready_tx.send(());
                let _ = stop_rx.recv();
            });
            ready_rx.recv().unwrap();
            let error = windshare_activation::receive_dispatch(endpoint).unwrap_err();
            let _ = stop_tx.send(());
            worker.join().unwrap();
            assert!(
                error.to_string().contains("background threads"),
                "expected multithreaded refusal, got: {error:#}"
            );
            std::process::exit(1);
        }
        if std::env::var_os(FORCE_PGRP_LEADER_ENV).is_some() {
            // Make this direct child a process group leader so the pre-fork `setsid()`
            // returns `EPERM` and exercises the post-fork `setsid()` fallback.
            // SAFETY: `setpgid(0, 0)` places the current process in its own process group.
            let rc = unsafe { libc::setpgid(0, 0) };
            assert_eq!(rc, 0, "setpgid failed: {}", io::Error::last_os_error());
        }

        let handoff = windshare_activation::receive_dispatch(endpoint).expect("receive_dispatch");

        let report = build_child_report(parent_pid, &handoff);
        if std::env::var_os(COLD_START_OWNER_ENV).is_some() {
            let _owner = handoff
                .scope
                .elect()
                .expect("elect in-place")
                .expect("cold-start detached dispatcher should win election in-place");
            let instance = IntentId::new();
            let (done_tx, done_rx) = mpsc::channel();
            let _server = Server::start(handoff.scope, move |request| match request {
                Request::Probe => Reply::Status {
                    instance,
                    phase: Phase::Running,
                },
                Request::Activate { .. } => {
                    let _ = done_tx.send(());
                    Reply::Accepted { instance }
                }
            })
            .expect("start in-place server");
            write_report(&report_path, &report);
            done_rx
                .recv_timeout(DELIVERY_TIMEOUT)
                .expect("driver should activate in-place owner");
            return;
        }

        write_report(&report_path, &report);
        windshare_activation::deliver(
            &handoff.scope,
            &handoff.envelope.activation,
            handoff.envelope.activation_token,
            windshare_activation::OwnerLaunch::new(&std::env::current_exe().unwrap()),
        )
        .expect("deliver detached handoff");
    }

    fn build_child_report(
        parent_pid: u32,
        handoff: &windshare_activation::DispatchHandoff,
    ) -> String {
        let detached_pid = std::process::id();
        let (ppid, session_id) = read_proc_parent_and_session(detached_pid);
        let stdin_target = fs::read_link(format!("/proc/{detached_pid}/fd/0"))
            .unwrap()
            .display()
            .to_string();
        let stdout_target = fs::read_link(format!("/proc/{detached_pid}/fd/1"))
            .unwrap()
            .display()
            .to_string();
        let stderr_target = fs::read_link(format!("/proc/{detached_pid}/fd/2"))
            .unwrap()
            .display()
            .to_string();
        let has_env_token = std::env::var_os(linux_activation::ACTIVATION_TOKEN_ENV).is_some();
        let envelope_token = handoff
            .envelope
            .activation_token
            .as_ref()
            .map_or("", ActivationToken::as_str);
        format!(
            "parent_pid={parent_pid}\ndetached_pid={detached_pid}\nppid={ppid}\n\
             session_id={session_id}\nstdin={stdin_target}\nstdout={stdout_target}\n\
             stderr={stderr_target}\nhas_env_token={has_env_token}\n\
             envelope_token={envelope_token}\n"
        )
    }

    fn write_report(report_path: &Path, report: &str) {
        let tmp = PathBuf::from(format!("{}.tmp", report_path.display()));
        fs::write(&tmp, report).unwrap();
        fs::rename(&tmp, report_path).unwrap();
    }

    fn run_case(mode: DriverMode) {
        let dir = tempfile::tempdir().unwrap();
        let runtime_dir = dir.path().join("runtime");
        fs::create_dir(&runtime_dir).unwrap();
        fs::set_permissions(&runtime_dir, fs::Permissions::from_mode(RUNTIME_DIR_MODE)).unwrap();
        let report_path = dir.path().join("report.txt");
        let shared_root = dir.path().join("shared.txt");
        fs::write(&shared_root, b"payload").unwrap();

        // Run the driver in an isolated child process so `XDG_RUNTIME_DIR` and
        // `XDG_ACTIVATION_TOKEN` stay scoped to this test case without mutating our env.
        let mut command = Command::new(std::env::current_exe().unwrap());
        command
            .arg("--driver-case")
            .arg(mode.as_arg())
            .env("XDG_RUNTIME_DIR", &runtime_dir)
            .env("DISPLAY", ":99")
            .env_remove("WAYLAND_DISPLAY")
            .env(linux_activation::ACTIVATION_TOKEN_ENV, "stale-host-token")
            .env(REPORT_ENV, &report_path)
            .env("WINDSHARE_TEST_SHARED_ROOT", &shared_root);
        if mode == DriverMode::WarmPgrpLeader {
            command.env(FORCE_PGRP_LEADER_ENV, "1");
        } else {
            command.env_remove(FORCE_PGRP_LEADER_ENV);
        }
        if mode == DriverMode::ColdInPlaceOwner {
            command.env(COLD_START_OWNER_ENV, "1");
        } else {
            command.env_remove(COLD_START_OWNER_ENV);
        }
        if mode == DriverMode::MultithreadedReject {
            command.env(FORCE_MULTITHREADED_ENV, "1");
        } else {
            command.env_remove(FORCE_MULTITHREADED_ENV);
        }
        let status = command.status().unwrap();
        assert!(
            status.success(),
            "driver case (mode={}) failed with {status}",
            mode.as_arg()
        );
    }

    fn start_warm_server(
        scope: &Scope,
    ) -> (
        windshare_activation::InstanceOwner,
        Server,
        mpsc::Receiver<(Activation, ForegroundPresentation)>,
    ) {
        let owner = scope.elect().unwrap().expect("elect test instance");
        let instance = IntentId::new();
        let (tx, rx) = mpsc::channel();
        let server = Server::start(scope.clone(), move |request| match request {
            Request::Probe => Reply::Status {
                instance,
                phase: Phase::Running,
            },
            Request::Activate {
                instance: target,
                activation,
                foreground,
                ..
            } => {
                assert_eq!(target, instance);
                let _ = tx.send((activation, foreground));
                Reply::Accepted { instance }
            }
        })
        .unwrap();
        (owner, server, rx)
    }

    fn assert_detached_report(
        report: &str,
        mode: DriverMode,
        caller_session_id: u32,
        expected_token: &ActivationToken,
    ) {
        let fields: HashMap<&str, &str> = report
            .lines()
            .filter_map(|line| line.split_once('='))
            .collect();
        let parent_pid: u32 = fields["parent_pid"].parse().unwrap();
        let detached_pid: u32 = fields["detached_pid"].parse().unwrap();
        let session_id: u32 = fields["session_id"].parse().unwrap();

        assert_ne!(detached_pid, parent_pid);
        assert_ne!(session_id, caller_session_id);
        if mode == DriverMode::WarmPgrpLeader {
            assert_eq!(
                session_id, detached_pid,
                "post-fork setsid fallback should create a session led by the detached child"
            );
        } else {
            assert_ne!(
                session_id, detached_pid,
                "pre-fork setsid should leave the detached child as a non-session-leader"
            );
        }
        assert_eq!(fields["stdin"], "/dev/null");
        assert_eq!(fields["stdout"], "/dev/null");
        assert_eq!(fields["stderr"], "/dev/null");
        assert_eq!(fields["has_env_token"], "false");
        assert_eq!(fields["envelope_token"], expected_token.as_str());
        assert_not_direct_child(parent_pid);
        assert_not_direct_child(detached_pid);
    }

    // A concurrent spawn can briefly inherit the flock descriptor before exec.
    // Only this driver owns it, so dropping the owner must release it immediately.
    fn assert_exclusive_election(scope: &Scope) {
        let contender_can_acquire = || {
            let contender = scope.clone();
            std::thread::spawn(move || contender.elect().unwrap().is_some())
                .join()
                .unwrap()
        };
        let owner = scope.elect().unwrap().expect("elect initial owner");
        assert!(!contender_can_acquire(), "second owner acquired the lock");
        drop(owner);
        assert!(contender_can_acquire(), "lock outlived its owner");
    }

    fn run_driver_case(mode: DriverMode) {
        let scope = Scope::current().unwrap();
        if mode == DriverMode::InstanceElection {
            assert_exclusive_election(&scope);
            return;
        }
        let report_path = PathBuf::from(std::env::var_os(REPORT_ENV).unwrap());
        let shared_root = PathBuf::from(std::env::var_os("WINDSHARE_TEST_SHARED_ROOT").unwrap());

        let warm_server = matches!(mode, DriverMode::WarmNormal | DriverMode::WarmPgrpLeader)
            .then(|| start_warm_server(&scope));
        let expected_activation = Activation::ShareSelection(ShareIntent::new(
            EntrySource::FileManager,
            vec![shared_root],
        ));
        let expected_token = ActivationToken::parse("tok-self-detach-e2e").unwrap();
        let (_, caller_session_id) = read_proc_parent_and_session(std::process::id());

        let started = Instant::now();
        let handoff_result = linux_activation::dispatch::from_shell(
            &std::env::current_exe().unwrap(),
            &expected_activation,
            Some(expected_token.clone()),
        );
        assert!(
            started.elapsed() < FAST_HANDOFF_BUDGET,
            "from_shell took too long: {:?}",
            started.elapsed()
        );

        if mode == DriverMode::MultithreadedReject {
            let error = handoff_result.unwrap_err();
            let message = format!("{error:#}");
            assert!(
                message.contains("cannot self-detach after background threads started"),
                "expected concrete detach rejection from dispatcher, got: {message}"
            );
            let report = wait_for_file(&report_path, DELIVERY_TIMEOUT);
            let parent_pid: u32 = report
                .trim()
                .strip_prefix("parent_pid=")
                .unwrap()
                .parse()
                .unwrap();
            assert_not_direct_child(parent_pid);
            return;
        }
        handoff_result.unwrap();

        let report = wait_for_file(&report_path, DELIVERY_TIMEOUT);
        assert_detached_report(&report, mode, caller_session_id, &expected_token);

        if let Some((_owner, _server, rx)) = warm_server {
            let (delivered_activation, delivered_foreground) = rx
                .recv_timeout(DELIVERY_TIMEOUT)
                .expect("detached child should deliver activation to running server");
            assert_eq!(delivered_activation, expected_activation);
            assert_eq!(
                delivered_foreground,
                ForegroundPresentation::WithToken(expected_token)
            );
        } else {
            // Confirm the detached `--dispatch` child itself now owns the single-instance lock
            // and answers IPC directly on the scope without spawning another process.
            assert!(
                scope.elect().unwrap().is_none(),
                "in-place cold-start owner should hold the single-instance lock"
            );
            windshare_activation::deliver(
                &scope,
                &Activation::ShowWindow,
                None,
                windshare_activation::OwnerLaunch::new(Path::new("must-not-spawn")),
            )
            .expect("activate in-place detached owner");
        }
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
}
