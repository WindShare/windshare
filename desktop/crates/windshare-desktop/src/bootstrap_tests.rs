use super::*;
use std::{fs, path::PathBuf};

fn registered_executable(root: &Path) -> PathBuf {
    let generation = "1.0.0.0-1-msix";
    let directory = root.join("versions").join(generation);
    fs::create_dir_all(&directory).unwrap();
    fs::write(root.join("windshare-active"), generation).unwrap();
    directory.join("windshare.exe")
}

#[test]
fn share_failures_keep_the_source_or_recipient_guidance() {
    let root = tempfile::tempdir().unwrap();
    let registered = registered_executable(root.path());
    for failure in [
        anyhow::Error::new(io::Error::from(io::ErrorKind::NotFound)).context("source unavailable"),
        anyhow::anyhow!("selection rejected"),
    ] {
        let guidance = failure.to_string();
        let error = start(&registered, false, || (), || Err(failure)).unwrap_err();
        assert!(matches!(error, BootstrapError::Activation(_)));
        assert_eq!(error.message(), guidance);
    }
}

#[test]
fn only_unhandled_activations_need_to_launch_the_installed_owner() {
    let root = tempfile::tempdir().unwrap();
    let registered = registered_executable(root.path());
    for status in [ExitCode::SUCCESS, ExitCode::FAILURE] {
        assert_eq!(
            start(&registered, false, || (), || Ok(Some(status))).unwrap(),
            status
        );
    }

    let error = start(&registered, false, || (), || Ok(None)).unwrap_err();
    assert!(matches!(error, BootstrapError::Launch(_)));
    assert!(error.message().starts_with(installation::REPAIR_MESSAGE));
}

#[test]
fn share_target_flushes_worker_events_before_returning_a_reported_failure() {
    let root = tempfile::tempdir().unwrap();
    let registered = registered_executable(root.path());
    let intent_id = windshare_activation::IntentId::new();
    let status = start(
        &registered,
        false,
        || logging::start_with(Some(root.path().to_owned()), logging::DEFAULT_FILTER.into()),
        || {
            // WinRT acquisition runs off the bootstrap thread, so a thread-local
            // subscriber would silently lose the only record of a reported error.
            std::thread::spawn(move || {
                const TARGET: &str = "windshare_activation::windows::share_target";
                tracing::info!(target: TARGET, event = "activation.system_data_retrieved", %intent_id);
                tracing::error!(target: TARGET, event = "activation.system_share_failed", %intent_id);
            })
            .join()
            .unwrap();
            Ok(Some(ExitCode::FAILURE))
        },
    )
    .unwrap();

    assert_eq!(status, ExitCode::FAILURE);
    let logs = logging::directory().unwrap();
    assert!(logs.starts_with(root.path()));
    let file = fs::read_dir(logs).unwrap().next().unwrap().unwrap().path();
    let records = fs::read_to_string(file).unwrap();
    let id = intent_id.to_string();
    for event in [
        "activation.system_data_retrieved",
        "activation.system_share_failed",
    ] {
        assert!(
            records
                .lines()
                .any(|line| line.contains(event) && line.contains(&id))
        );
    }
}

#[test]
fn runtime_launch_leaves_logging_to_the_runtime() {
    let root = tempfile::tempdir().unwrap();
    registered_executable(root.path());
    let executable = root.path().join("windshare.exe");
    for diagnostic in [false, true] {
        let result = start(
            &executable,
            diagnostic,
            || unreachable!(),
            || unreachable!(),
        );
        assert!(matches!(result, Err(BootstrapError::RuntimeLoad(_))));
    }
}

#[test]
fn invalid_installation_is_reported_before_acquiring_the_share() {
    let root = tempfile::tempdir().unwrap();
    let registered = registered_executable(root.path());
    fs::write(root.path().join("windshare-active"), "invalid").unwrap();
    let error = start(&registered, false, || unreachable!(), || unreachable!()).unwrap_err();
    assert!(matches!(error, BootstrapError::Installation(_)));
    assert!(error.message().starts_with(installation::REPAIR_MESSAGE));
}
