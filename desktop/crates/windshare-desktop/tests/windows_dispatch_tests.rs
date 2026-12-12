#![cfg(windows)]

use std::{fs, path::PathBuf};
use windshare_activation::{
    Activation, EntrySource, MAX_SELECTED_ROOTS, ShareIntent,
    windows::{dispatch, installation},
};

#[test]
fn missing_runtime_rejects_the_shell_handoff_before_acceptance() {
    let root = tempfile::tempdir().unwrap();
    let generation = "1.0.0.0-1-classic";
    let payload = root.path().join("versions").join(generation);
    fs::create_dir_all(&payload).unwrap();
    fs::write(root.path().join("windshare-active"), generation).unwrap();
    let executable =
        installation::application_executable(&payload.join("windshare_shell.dll")).unwrap();
    fs::copy(env!("CARGO_BIN_EXE_windshare-bootstrap"), &executable).unwrap();

    // Exceed the pipe buffer so a bootstrap that replies without draining
    // Explorer's request cannot accidentally pass with a small selection.
    let roots = (0..MAX_SELECTED_ROOTS)
        .map(|i| PathBuf::from(format!(r"C:\selection\file-{i}.txt")))
        .collect();
    let activation = Activation::ShareSelection(ShareIntent::new(EntrySource::FileManager, roots));
    let error = dispatch::from_shell(&executable, &activation).unwrap_err();
    // A local spawn failure can carry the same repair advice as context.
    // Only a remote rejection delivers it as the cause of the failure.
    assert!(
        error
            .root_cause()
            .to_string()
            .starts_with(installation::REPAIR_MESSAGE),
        "expected a bootstrap rejection, got {error:#}"
    );
}
