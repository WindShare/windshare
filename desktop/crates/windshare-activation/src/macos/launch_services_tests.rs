use super::*;
use crate::{
    OwnerLaunch,
    macos::{
        FailureEndpoint,
        bundle::{CliLauncher, OwnerLaunchSpec, build_owner_launch_spec},
    },
};
use std::{
    path::Path,
    process::{Command, Stdio},
    time::Duration,
};

fn request(origin: LaunchOrigin) -> LaunchServicesRequest {
    bundle_request(OwnerLaunch::from_invocation(executable(), origin))
}

fn executable() -> &'static Path {
    Path::new("/Applications/WindShare.app/Contents/MacOS/windshare")
}

fn bundle_request(launch: OwnerLaunch<'_>) -> LaunchServicesRequest {
    let OwnerLaunchSpec::LaunchServices(request) = build_owner_launch_spec(launch, None, |_| None)
    else {
        panic!("expected bundle launch");
    };
    request
}

#[test]
fn only_installed_commands_suppress_launch_services_prompts() {
    for launcher in [CliLauncher::Wrapper, CliLauncher::ExternalSymlink] {
        let (config, failures) =
            configuration(&request(LaunchOrigin::InstalledCli(launcher))).unwrap();
        assert!(failures.is_some());
        assert!(!config.promptsUserIfNeeded(), "{launcher:?}");
    }
    let (desktop, failures) = configuration(&request(LaunchOrigin::Desktop)).unwrap();
    assert!(failures.is_none());
    assert!(desktop.promptsUserIfNeeded());
    assert!(desktop.createsNewApplicationInstance());
    assert!(!desktop.allowsRunningApplicationSubstitution());

    let dock = bundle_request(OwnerLaunch::dock_handoff(executable()));
    let (config, failures) = configuration(&dock).unwrap();
    assert!(failures.is_some());
    assert!(config.promptsUserIfNeeded());
    assert!(config.createsNewApplicationInstance());
    assert!(!config.allowsRunningApplicationSubstitution());
}

#[test]
fn configuration_targets_the_selected_copy_and_keeps_values_intact() {
    let (config, _inbox) = configuration(&LaunchServicesRequest {
        compact: true,
        environment: vec![("RUST_LOG", "windshare=debug,app=info".into())],
        ..request(LaunchOrigin::InstalledCli(CliLauncher::Wrapper))
    })
    .unwrap();
    assert!(!config.createsNewApplicationInstance());
    assert!(!config.allowsRunningApplicationSubstitution());
    let args = config.arguments();
    let args = args
        .iter()
        .map(|arg| arg.to_string().into())
        .collect::<Vec<_>>();
    let (_, compact) = FailureEndpoint::parse(&args).unwrap();
    assert!(compact);
    let env = config.environment();
    let value = env.objectForKey(&NSString::from_str("RUST_LOG")).unwrap();
    assert_eq!(value.to_string(), "windshare=debug,app=info");
    let (regular, _) = configuration(&request(LaunchOrigin::Desktop)).unwrap();
    assert_eq!(regular.arguments().count(), 0);
}

#[test]
fn workspace_reports_a_missing_bundle_without_an_app_run_loop() {
    let dir = tempfile::tempdir().unwrap();
    let launch = BundleLaunch::open(&LaunchServicesRequest {
        bundle: dir.path().join("Missing.app"),
        ..request(LaunchOrigin::InstalledCli(CliLauncher::Wrapper))
    })
    .unwrap();
    let LaunchState::Pending(rx) = launch.state else {
        panic!("expected an asynchronous launch");
    };
    let result = rx
        .recv_timeout(Duration::from_secs(5))
        .expect("Launch Services completion");
    assert!(result.is_err(), "a nonexistent bundle cannot open");
}

#[test]
fn launch_error_reaches_the_cli_with_its_original_domain_and_code() {
    let (tx, rx) = mpsc::channel();
    let mut launch = BundleLaunch {
        state: LaunchState::Pending(rx),
        failures: None,
    };
    assert_eq!(launch.poll_exit().unwrap(), None);
    let domain = NSString::from_str("WindShareTest");
    // SAFETY: No user-info dictionary is passed.
    let error = unsafe { NSError::errorWithDomain_code_userInfo(&domain, 42, None) };
    tx.send(launch_result(None, Some(&error), 0.0)).unwrap();
    let failure = launch.poll_exit().unwrap_err();
    assert!(matches!(
        failure.downcast_ref(),
        Some(StartupFailure::Application(_))
    ));
    assert!(
        failure.to_string().contains("WindShareTest 42"),
        "{failure:#}"
    );
}

#[test]
fn explicit_failure_wins_before_the_launch_callback_and_after_exit() {
    for request in [
        request(LaunchOrigin::InstalledCli(CliLauncher::Wrapper)),
        bundle_request(OwnerLaunch::dock_handoff(executable())),
    ] {
        for exited in [false, true] {
            let (config, failures) = configuration(&request).unwrap();
            let args = config
                .arguments()
                .iter()
                .map(|arg| arg.to_string().into())
                .collect::<Vec<_>>();
            let (launcher, _) = FailureEndpoint::parse(&args).unwrap();
            let (tx, rx) = mpsc::channel();
            let mut launch = BundleLaunch {
                state: LaunchState::Pending(rx),
                failures,
            };
            assert_eq!(launch.poll_exit().unwrap(), None);
            let failure = StartupFailure::Listener("listener unavailable".into());
            launcher.report(&failure);
            if exited {
                tx.send(Ok(LaunchObservation::Instance {
                    watch: ExitWatch::Exited,
                    preexisting: false,
                }))
                .unwrap();
            }
            let error = launch.poll_exit().unwrap_err();
            assert_eq!(error.to_string(), failure.message());
            assert_eq!(error.downcast_ref::<StartupFailure>(), Some(&failure));
        }
    }
}

#[test]
fn missing_pid_or_lost_callback_cannot_establish_an_exit() {
    for pid in [-1, 0] {
        assert!(!ExitWatch::attach(pid).exited());
    }
    let (tx, rx) = mpsc::channel();
    let mut launch = BundleLaunch {
        state: LaunchState::Pending(rx),
        failures: None,
    };
    drop(tx);
    assert_eq!(launch.poll_exit().unwrap(), None);
    assert_eq!(launch.poll_exit().unwrap(), None);
}

#[test]
fn exit_watch_observes_only_the_returned_process_even_without_a_run_loop() {
    // A pipe keeps the target alive until registration, without timing assumptions.
    let mut child = Command::new("/bin/cat")
        .stdin(Stdio::piped())
        .spawn()
        .unwrap();
    let pid = i32::try_from(child.id()).unwrap();
    let watch = ExitWatch::attach(pid);
    let (tx, rx) = mpsc::channel();
    let mut launch = BundleLaunch {
        state: LaunchState::Pending(rx),
        failures: None,
    };
    tx.send(Ok(LaunchObservation::Instance {
        watch,
        preexisting: false,
    }))
    .unwrap();
    assert!(Command::new("/usr/bin/true").status().unwrap().success());
    assert_eq!(launch.poll_exit().unwrap(), None);
    // Child::wait closes stdin, allowing cat to exit.
    child.wait().unwrap();
    let expected = Some(ExitOutcome::StatusUnavailable { preexisting: false });
    assert_eq!(launch.poll_exit().unwrap(), expected);
    assert_eq!(launch.poll_exit().unwrap(), expected);
    assert!(ExitWatch::attach(pid).exited(), "exit before registration");
}
