use super::*;
use std::{
    process::{Command, Stdio},
    time::Duration,
};

#[test]
fn configuration_targets_the_selected_copy_and_keeps_values_intact() {
    let config = configuration(true, &[("RUST_LOG", "windshare=debug,app=info".into())]).unwrap();
    assert!(!config.createsNewApplicationInstance());
    assert!(!config.allowsRunningApplicationSubstitution());
    let args = config.arguments();
    assert_eq!(args.count(), 1);
    assert_eq!(
        args.objectAtIndex(0).to_string(),
        crate::launch::COMPACT_FLAG
    );
    let env = config.environment();
    let value = env.objectForKey(&NSString::from_str("RUST_LOG")).unwrap();
    assert_eq!(value.to_string(), "windshare=debug,app=info");
    assert_eq!(configuration(false, &[]).unwrap().arguments().count(), 0);
}

#[test]
fn workspace_reports_a_missing_bundle_without_an_app_run_loop() {
    let dir = tempfile::tempdir().unwrap();
    let missing = dir.path().join("Missing.app");
    let launch = BundleLaunch::open(&missing, false, &[]).unwrap();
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
    };
    assert_eq!(launch.poll_exit().unwrap(), None);
    let domain = NSString::from_str("WindShareTest");
    // SAFETY: No user-info dictionary is passed.
    let error = unsafe { NSError::errorWithDomain_code_userInfo(&domain, 42, None) };
    tx.send(launch_result(None, Some(&error), 0.0)).unwrap();
    let failure = launch.poll_exit().unwrap_err();
    assert!(
        failure.to_string().contains("WindShareTest 42"),
        "{failure:#}"
    );
}

#[test]
fn missing_pid_or_lost_callback_cannot_establish_an_exit() {
    for pid in [-1, 0] {
        assert!(!ExitWatch::attach(pid).exited());
    }
    let (tx, rx) = mpsc::channel();
    let mut launch = BundleLaunch {
        state: LaunchState::Pending(rx),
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
