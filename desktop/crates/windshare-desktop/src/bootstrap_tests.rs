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
        let error = start(&registered, false, || Err(failure)).unwrap_err();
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
            start(&registered, false, || Ok(Some(status))).unwrap(),
            status
        );
    }

    let error = start(&registered, false, || Ok(None)).unwrap_err();
    assert!(matches!(error, BootstrapError::Launch(_)));
    assert!(error.message().starts_with(installation::REPAIR_MESSAGE));
}

#[test]
fn invalid_installation_is_reported_before_acquiring_the_share() {
    let root = tempfile::tempdir().unwrap();
    let registered = registered_executable(root.path());
    fs::write(root.path().join("windshare-active"), "invalid").unwrap();
    let error = start(&registered, false, || unreachable!()).unwrap_err();
    assert!(matches!(error, BootstrapError::Installation(_)));
    assert!(error.message().starts_with(installation::REPAIR_MESSAGE));
}
