use std::{fs, process::Command};

#[test]
fn rejected_launch_never_opens_the_profile_output() {
    let directory = tempfile::tempdir().unwrap();
    let profile = directory.path().join("motion.csv");
    let mut launch = Command::new(env!("CARGO_BIN_EXE_windshare"));
    // Conflicting modes fail before loading the native host or contacting a real desktop.
    launch
        .args(["--host-check", "--preview"])
        .env("WINDSHARE_MOTION_PROFILE", &profile);

    assert_eq!(launch.output().unwrap().status.code(), Some(1));
    assert!(!profile.exists());

    let samples = b"existing frame samples\n";
    fs::write(&profile, samples).unwrap();
    assert_eq!(launch.output().unwrap().status.code(), Some(1));
    assert_eq!(fs::read(profile).unwrap(), samples);
}
