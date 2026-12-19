use super::{DockHandoff, DockRequest, Scope, bundle::CLI_LAUNCH_ENV, exit_watch::ExitWatch};
use crate::{
    Activation, DeliveryError, EntrySource, InstallChannel, IntentId, Phase, Reply, Request,
    Server, launch::StartupFailure, transport::Channel, unix::socket::Connection,
};
use block2::RcBlock;
use objc2::rc::autoreleasepool;
use objc2_app_kit::{NSRunningApplication, NSWorkspace, NSWorkspaceOpenConfiguration};
use objc2_foundation::{NSArray, NSError, NSMutableDictionary, NSString, NSURL};
use std::{
    fs,
    path::{Path, PathBuf},
    process::{Command, Stdio},
    sync::mpsc,
    thread,
    time::{Duration, Instant},
};

const STARTUP_LIMIT: Duration = Duration::from_secs(40);
const EARLY_EXIT_LIMIT: Duration = Duration::from_secs(15);
const REGISTRATION_LIMIT: Duration = Duration::from_secs(10);
const CLEANUP_LIMIT: Duration = Duration::from_secs(5);
const POLL_INTERVAL: Duration = Duration::from_millis(50);
const SETTINGS: &str = "test settings.json";
const SELECTION: &str = "test selection.txt";
const PROFILE: &str = "motion.csv";
const SAMPLES: &[u8] = b"existing frame samples\n";

fn invoke(mut command: Command, expected: i32, limit: Duration) -> String {
    // A modal alert can hold stderr open indefinitely, even after a CLI times out.
    let stderr = tempfile::NamedTempFile::new().unwrap();
    let mut child = command
        .env_remove("CI")
        .stdin(Stdio::null())
        .stdout(Stdio::null())
        .stderr(stderr.reopen().unwrap())
        .spawn()
        .unwrap();
    eprintln!(
        "macos.cli_invoked pid={} expected_status={expected}",
        child.id()
    );
    let deadline = Instant::now() + limit;
    let status = loop {
        if let Some(status) = child.try_wait().unwrap() {
            break status;
        }
        if Instant::now() >= deadline {
            let _ = child.kill();
            let _ = child.wait();
            panic!("launcher timed out after {limit:?}");
        }
        thread::sleep(POLL_INTERVAL);
    };
    let message = fs::read_to_string(stderr.path()).unwrap();
    assert_eq!(status.code(), Some(expected), "{message}");
    message
}

fn launcher(root: &Path, executable: &str) -> Command {
    let mut command = Command::new(root.join(executable));
    command
        .current_dir(root)
        .env_remove(CLI_LAUNCH_ENV)
        .env_remove("WINDSHARE_CONFIG_FILE")
        .env("WINDSHARE_MOTION_PROFILE", PROFILE);
    command
}

fn probe(scope: &Scope) -> (u32, IntentId) {
    let conn = Connection::connect(&scope.socket).unwrap();
    let deadline = Instant::now() + crate::server::EXCHANGE_TIMEOUT;
    conn.send(&Request::Probe, deadline).unwrap();
    let status = conn.receive::<Reply>(deadline).unwrap();
    conn.send(&(), deadline).unwrap();
    let Reply::Status {
        instance,
        phase: Phase::Running,
    } = status
    else {
        panic!("owner is not running: {status:?}");
    };
    (conn.peer.pid, instance)
}

struct StagedApp(PathBuf);

impl StagedApp {
    fn verify_owner(&self, pid: u32) {
        // The activation server can answer before Launch Services publishes the app.
        let deadline = Instant::now() + REGISTRATION_LIMIT;
        loop {
            let apps = self.processes();
            if !apps.is_empty() {
                assert_eq!(apps.len(), 1);
                assert_eq!(u32::try_from(apps[0].processIdentifier()).unwrap(), pid);
                return;
            }
            assert!(
                Instant::now() < deadline,
                "bundle registration missing for {pid}"
            );
            thread::sleep(POLL_INTERVAL);
        }
    }

    fn verify_idle_quit(&self, scope: &Scope, root: &Path) {
        let mut launch = launcher(root, "windshare-cli-wrapper");
        launch.env("WINDSHARE_CONFIG_FILE", SETTINGS);
        invoke(launch, 0, STARTUP_LIMIT);
        let (pid, _) = probe(scope);
        self.verify_owner(pid);
        let app = self.processes().pop().unwrap();
        let mut watch = ExitWatch::attach(app.processIdentifier());
        assert!(app.terminate(), "could not request normal termination");
        let deadline = Instant::now() + EARLY_EXIT_LIMIT;
        while !watch.exited() {
            assert!(Instant::now() < deadline, "idle owner did not quit");
            thread::sleep(POLL_INTERVAL);
        }
        assert!(
            scope.elect().unwrap().is_some(),
            "idle owner retained its lock"
        );
    }

    fn processes(&self) -> Vec<objc2::rc::Retained<NSRunningApplication>> {
        let id = NSString::from_str(InstallChannel::Development.desktop_app_id());
        NSRunningApplication::runningApplicationsWithBundleIdentifier(&id)
            .iter()
            .filter(|app| {
                app.bundleURL()
                    .and_then(|url| url.to_file_path())
                    .and_then(|path| path.canonicalize().ok())
                    .as_ref()
                    == Some(&self.0)
            })
            .collect()
    }
}

impl Drop for StagedApp {
    fn drop(&mut self) {
        // A failed handoff may leave an app without a socket. Only the exact
        // bundle extracted into this job's private directory belongs to us.
        for app in self.processes() {
            let mut watch = ExitWatch::attach(app.processIdentifier());
            let _ = app.forceTerminate();
            let deadline = Instant::now() + CLEANUP_LIMIT;
            while !watch.exited() && Instant::now() < deadline {
                thread::sleep(POLL_INTERVAL);
            }
        }
    }
}

const PROBE_CLI: &str = "LaunchProbe.app/Contents/MacOS/windshare";

fn verify_early_exit(root: &Path) {
    // Launch Services runs the probe named by Info.plist, while the CLI in
    // the same bundle uses the normal environment filter and exit observer.
    let mut command = launcher(root, PROBE_CLI);
    command
        .env(CLI_LAUNCH_ENV, "1")
        .env("WINDSHARE_CONFIG_FILE", SETTINGS)
        .env("WINDSHARE_TRACE", "1")
        .env("RUST_LOG", "windshare=info")
        .env("WINDSHARE_UNLISTED_PROBE", "synthetic")
        .env("UNRELATED_LAUNCH_PROBE", "synthetic");
    let message = invoke(command, 1, EARLY_EXIT_LIMIT);
    assert_ne!(message.trim(), "");
    let report = fs::read_to_string(root.join("launch-report")).unwrap();
    assert_eq!(report, "ok");
}

fn verify_startup_failure(app: &StagedApp, scope: &Scope, root: &Path) {
    // In this isolated development session a directory at the socket path
    // makes the real app fail before it can answer even the first probe.
    let blocker = tempfile::Builder::new()
        .prefix(scope.socket.file_name().unwrap())
        .rand_bytes(0)
        .tempdir_in(&scope.directory)
        .unwrap();
    assert_eq!(blocker.path(), scope.socket);
    let message = invoke(launcher(root, "windshare-cli-wrapper"), 1, EARLY_EXIT_LIMIT);
    assert!(
        message.contains(&*scope.socket.to_string_lossy()),
        "{message}"
    );

    // Use the same broken listener for a retiring desktop. An exit or timeout
    // alone would not prove that the successor returned the actual cause.
    let mut dock = DockHandoff::for_executable(
        scope.clone(),
        app.0.join("Contents/MacOS/windshare"),
        true,
        Instant::now() + EARLY_EXIT_LIMIT,
    )
    .unwrap();
    let Err(DeliveryError::NotSubmitted(error)) = dock.deliver(DockRequest::Reopen) else {
        panic!("the successor cannot accept requests without a listener");
    };
    assert!(
        matches!(error.downcast_ref(), Some(StartupFailure::Listener(detail))
        if detail.contains(&*scope.socket.to_string_lossy())),
        "{error:#}"
    );

    // Receiving the cause alone is insufficient if the app still waits on a modal.
    let deadline = Instant::now() + CLEANUP_LIMIT;
    for process in app.processes() {
        let mut watch = ExitWatch::attach(process.processIdentifier());
        while !watch.exited() {
            assert!(Instant::now() < deadline, "failed app did not exit");
            thread::sleep(POLL_INTERVAL);
        }
    }
}

fn secondary_launch_watch(
    app: Option<&NSRunningApplication>,
    error: Option<&NSError>,
) -> Result<(libc::pid_t, ExitWatch), String> {
    if let Some(error) = error {
        return Err(format!(
            "Launch Services open failed: {} ({} {})",
            error.localizedDescription(),
            error.domain(),
            error.code()
        ));
    }
    let app = app.ok_or_else(|| "Launch Services returned neither app nor error".to_owned())?;
    let pid = app.processIdentifier();
    let terminated = app.isTerminated();
    eprintln!("macos.secondary_launched pid={pid} terminated={terminated}");
    let watch = if terminated {
        ExitWatch::Exited
    } else {
        ExitWatch::attach(pid)
    };
    Ok((pid, watch))
}

fn launch_secondary_bundle(bundle: &Path, paths: &[PathBuf]) {
    // `/usr/bin/open -W` fails with ESRCH from kevent() when a short-lived
    // forwarding instance exits before `open` starts watching its PID. Launch
    // via NSWorkspace and observe exit with ExitWatch, which treats ESRCH as
    // already exited while still waiting for live instances before asserting.
    let rx = autoreleasepool(|_| {
        let app_url = NSURL::from_directory_path(bundle).unwrap();
        let config = NSWorkspaceOpenConfiguration::configuration();
        config.setCreatesNewApplicationInstance(true);
        config.setAllowsRunningApplicationSubstitution(false);
        config.setPromptsUserIfNeeded(false);
        let environment = NSMutableDictionary::<NSString, NSString>::new();
        environment.insert(&*NSString::from_str("CI"), &NSString::from_str("1"));
        config.setEnvironment(&environment);

        let (tx, rx) = mpsc::channel();
        let completion =
            RcBlock::new(move |app: *mut NSRunningApplication, error: *mut NSError| {
                // SAFETY: AppKit lends both nullable objects for this callback only.
                let (app, error) = unsafe { (app.as_ref(), error.as_ref()) };
                let _ = tx.send(secondary_launch_watch(app, error));
            });
        let workspace = NSWorkspace::sharedWorkspace();
        if paths.is_empty() {
            workspace.openApplicationAtURL_configuration_completionHandler(
                &app_url,
                &config,
                Some(&completion),
            );
        } else {
            let urls: Vec<_> = paths
                .iter()
                .map(|path| {
                    if path.is_dir() {
                        NSURL::from_directory_path(path)
                    } else {
                        NSURL::from_file_path(path)
                    }
                    .unwrap()
                })
                .collect();
            let urls = NSArray::from_retained_slice(&urls);
            workspace.openURLs_withApplicationAtURL_configuration_completionHandler(
                &urls,
                &app_url,
                &config,
                Some(&completion),
            );
        }
        rx
    });
    let (pid, mut watch) = rx
        .recv_timeout(EARLY_EXIT_LIMIT)
        .expect("Launch Services completion timed out")
        .unwrap();
    assert!(
        !matches!(watch, ExitWatch::Unavailable),
        "could not observe exit of secondary bundle pid={pid}"
    );
    let deadline = Instant::now() + EARLY_EXIT_LIMIT;
    while !watch.exited() {
        assert!(
            Instant::now() < deadline,
            "secondary bundle pid={pid} did not exit"
        );
        thread::sleep(POLL_INTERVAL);
    }
}

fn verify_secondary_bundle_launch(app: &StagedApp, scope: &Scope, root: &Path) {
    // An unbundled owner (such as cargo run) holds the channel lock but cannot
    // receive Apple events addressed to the installed bundle. No host is needed.
    let _owner = scope.elect().unwrap().expect("isolated development scope");
    let instance = IntentId::new();
    let (sent, received) = mpsc::channel();
    let _server = Server::start(scope.clone(), move |request| match request {
        Request::Probe => Reply::Status {
            instance,
            phase: Phase::Running,
        },
        Request::Activate { activation, .. } => {
            sent.send(activation).unwrap();
            Reply::Accepted { instance }
        }
    })
    .unwrap();

    let folder = root.join("分享目录 #1");
    fs::create_dir(&folder).unwrap();
    let selection = [root.join(SELECTION), folder];
    for paths in [&selection[..], &[]] {
        launch_secondary_bundle(&app.0, paths);
        let requests: Vec<_> = received.try_iter().collect();
        match requests.as_slice() {
            [Activation::ShareSelection(intent)] if !paths.is_empty() => {
                assert_eq!(intent.source, EntrySource::FileManager);
                assert_eq!(intent.roots, paths);
            }
            [Activation::ShowWindow] if paths.is_empty() => {}
            _ => panic!("unexpected handoff for {paths:?}: {requests:?}"),
        }
    }
}

#[test]
#[ignore = "requires the staged development package and an isolated macOS GUI session"]
fn packaged_cli_handoff() {
    let root = PathBuf::from(std::env::var_os("WINDSHARE_LAUNCH_FIXTURES").unwrap())
        .canonicalize()
        .unwrap();
    assert_eq!(InstallChannel::current(), InstallChannel::Development);
    let scope = Scope::current().unwrap();
    assert!(
        scope.elect().unwrap().is_some(),
        "refusing to use an existing desktop"
    );
    let bundle = root.join("WindShare Dev.app").canonicalize().unwrap();
    fs::write(
        root.join(SETTINGS),
        r#"{"profiles":[],"configured_relays_only":true}"#,
    )
    .unwrap();
    fs::write(root.join(SELECTION), b"synthetic input").unwrap();
    fs::write(root.join(PROFILE), SAMPLES).unwrap();
    verify_early_exit(&root);

    let app = StagedApp(bundle);
    verify_secondary_bundle_launch(&app, &scope, &root);
    verify_startup_failure(&app, &scope, &root);
    app.verify_idle_quit(&scope, &root);
    let mut cold = launcher(&root, "windshare-cli-wrapper");
    cold.env("WINDSHARE_CONFIG_FILE", SETTINGS)
        .args(["--live-share", SELECTION]);
    invoke(cold, 0, STARTUP_LIMIT);
    let owner = probe(&scope);
    app.verify_owner(owner.0);
    eprintln!("macos.cli_owner pid={} instance={}", owner.0, owner.1);

    for path in [PathBuf::from(SETTINGS), root.join(SETTINGS)] {
        let mut same = launcher(&root, "windshare-cli-symlink");
        same.env("WINDSHARE_CONFIG_FILE", path);
        invoke(same, 0, STARTUP_LIMIT);
        assert_eq!(probe(&scope), owner);
    }

    let mut different = launcher(&root, "windshare-cli-wrapper");
    let other = root.join("other.json");
    fs::copy(root.join(SETTINGS), &other).unwrap();
    different
        .env("WINDSHARE_CONFIG_FILE", other)
        .args(["--live-share", SELECTION]);
    let error = invoke(different, 1, EARLY_EXIT_LIMIT);
    assert!(error.contains("WINDSHARE_CONFIG_FILE"), "{error}");
    assert_eq!(probe(&scope), owner);

    // A profiler-enabled CLI must not open the GUI's output, even when
    // sharing succeeds. No configured relays can publish this fixture.
    for _ in 0..2 {
        let mut share = launcher(&root, PROBE_CLI);
        share
            .env(CLI_LAUNCH_ENV, "1")
            .args(["--live-share", SELECTION]);
        invoke(share, 0, STARTUP_LIMIT);
        assert_eq!(probe(&scope), owner);
        assert_eq!(fs::read(root.join(PROFILE)).unwrap(), SAMPLES);
    }
    app.verify_owner(owner.0);
    drop(app);
    assert!(
        scope.elect().unwrap().is_some(),
        "owner did not release its lock"
    );
}
