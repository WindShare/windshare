use std::env;

include!("../relay-access/src/build_format.rs");

fn main() {
    // Watch only build.rs, the shared format rules, and explicit build-stamp env vars
    // so everyday local commits and unrelated relay-access edits never invalidate Cargo
    // incremental builds or embed stale git dirty/commit stamps.
    println!("cargo:rerun-if-changed=build.rs");
    println!("cargo:rerun-if-changed=../relay-access/src/build_format.rs");
    println!("cargo:rerun-if-env-changed=WINDSHARE_BUILD_RELEASE");
    println!("cargo:rerun-if-env-changed=WINDSHARE_BUILD_COMMIT");
    println!("cargo:rerun-if-env-changed=WINDSHARE_BUILD_DIRTY");

    let release = read_env("WINDSHARE_BUILD_RELEASE");
    let commit = read_env("WINDSHARE_BUILD_COMMIT");
    let dirty_env = read_env("WINDSHARE_BUILD_DIRTY");

    let Some(commit) = commit else {
        assert!(
            release.is_none(),
            "WINDSHARE_BUILD_RELEASE requires WINDSHARE_BUILD_COMMIT"
        );
        assert!(
            dirty_env.is_none(),
            "WINDSHARE_BUILD_DIRTY requires WINDSHARE_BUILD_COMMIT"
        );
        // Always emit empty resolved values so ambient WINDSHARE_RESOLVED_BUILD_*
        // variables in the caller's environment cannot leak into option_env!.
        println!("cargo:rustc-env=WINDSHARE_RESOLVED_BUILD_RELEASE=");
        println!("cargo:rustc-env=WINDSHARE_RESOLVED_BUILD_COMMIT=");
        println!("cargo:rustc-env=WINDSHARE_RESOLVED_BUILD_DIRTY=");
        return;
    };

    assert!(
        is_valid_commit(&commit),
        "invalid WINDSHARE_BUILD_COMMIT: must be a 40-character lowercase hex SHA"
    );
    let dirty = dirty_env.as_deref().is_some_and(parse_dirty_flag);
    if let Some(tag) = release.as_deref() {
        assert!(
            is_valid_release(tag),
            "invalid WINDSHARE_BUILD_RELEASE: must have the form vX.Y.Z without leading zeroes"
        );
        assert!(
            !dirty,
            "invalid WINDSHARE_BUILD_* stamp: release build cannot be marked dirty"
        );
    }

    println!(
        "cargo:rustc-env=WINDSHARE_RESOLVED_BUILD_RELEASE={}",
        release.as_deref().unwrap_or("")
    );
    println!("cargo:rustc-env=WINDSHARE_RESOLVED_BUILD_COMMIT={commit}");
    println!("cargo:rustc-env=WINDSHARE_RESOLVED_BUILD_DIRTY={dirty}");
}

fn read_env(name: &str) -> Option<String> {
    env::var(name)
        .ok()
        .map(|value| value.trim().to_owned())
        .filter(|value| !value.is_empty())
}

fn parse_dirty_flag(raw: &str) -> bool {
    match raw {
        "true" | "1" => true,
        "false" | "0" => false,
        other => panic!("WINDSHARE_BUILD_DIRTY must be true/false/1/0, got '{other}'"),
    }
}
