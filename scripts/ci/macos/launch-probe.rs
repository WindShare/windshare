//! A one-shot bundle executable. Report only synthetic checks, never the environment.
use std::{env, fs};

// The report stays outside the signed LaunchProbe.app/Contents/MacOS/probe.
const FIXTURE_DEPTH: usize = 4;

fn main() {
    let executable = env::current_exe().unwrap().canonicalize().unwrap();
    let root = executable.ancestors().nth(FIXTURE_DEPTH).unwrap();
    let mut failures = Vec::new();
    for (name, expected) in [
        (
            "WINDSHARE_CONFIG_FILE",
            Some(root.join("test settings.json").into_os_string()),
        ),
        (
            "WINDSHARE_MOTION_PROFILE",
            Some(root.join("motion.csv").into_os_string()),
        ),
        ("WINDSHARE_TRACE", Some("1".into())),
        ("RUST_LOG", Some("windshare=info".into())),
        ("WINDSHARE_MACOS_CLI_LAUNCH", None),
        ("WINDSHARE_UNLISTED_PROBE", None),
        ("UNRELATED_LAUNCH_PROBE", None),
    ] {
        if env::var_os(name) != expected {
            failures.push(name);
        }
    }
    let report = if failures.is_empty() {
        "ok".to_owned()
    } else {
        failures.join(", ")
    };
    fs::write(root.join("launch-report"), report).unwrap();
}
