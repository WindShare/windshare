mod build_go_target;
mod build_overlay;

use build_go_target::{HostGoTarget, NO_GO_FLAGS};

use std::{
    env,
    path::{Path, PathBuf},
    process::Command,
};

const SUPERSHARE_ORIGIN_ENV: &str = "WINDSHARE_SUPERSHARE_ORIGIN";

fn resolve_supershare_origin(root: &Path, host_target: HostGoTarget) -> Option<String> {
    let raw = env::var_os(SUPERSHARE_ORIGIN_ENV)?;
    let origin = raw
        .into_string()
        .unwrap_or_else(|_| panic!("{SUPERSHARE_ORIGIN_ENV} must be valid UTF-8"));
    if origin.is_empty() {
        return Some(origin);
    }
    assert!(
        !origin.contains('\0'),
        "Invalid {SUPERSHARE_ORIGIN_ENV}: must not contain NUL bytes"
    );
    Some(validate_supershare_origin(root, &origin, host_target))
}

fn validate_supershare_origin(root: &Path, raw: &str, host_target: HostGoTarget) -> String {
    // Delegate validation to Go's engine/supershare parser so build-time checks
    // stay strictly aligned with runtime origin rules (including IDNA and IPv6)
    // without adding Rust build-dependencies or duplicating URL logic.
    let mut command = Command::new("go");
    command
        .current_dir(root)
        .env("GOWORK", "off")
        .env("GOTOOLCHAIN", "local")
        .env("CGO_ENABLED", "0")
        .env("GOFLAGS", NO_GO_FLAGS)
        .args(["run", "./cmd/windshare-host/internal/origincheck"])
        .arg(raw);
    host_target.apply(&mut command);
    let output = command
        .output()
        .expect("Install Go to validate WINDSHARE_SUPERSHARE_ORIGIN");
    if !output.status.success() {
        let detail = String::from_utf8_lossy(&output.stderr);
        let detail = detail.trim();
        panic!(
            "Invalid {SUPERSHARE_ORIGIN_ENV} ({raw:?}): {detail}. \
             Use an HTTPS origin such as \"https://donate.ourworld.top\", or empty \"\" to disable."
        );
    }
    let canonical = String::from_utf8(output.stdout)
        .expect("SuperShare origin validator emitted non-UTF-8 output");
    let canonical = canonical.trim_end_matches(['\r', '\n']);
    assert!(
        !canonical.is_empty()
            && !canonical.contains(char::is_whitespace)
            && !canonical.contains(['\'', '"', '\\'])
            && !canonical.chars().any(char::is_control),
        "Unexpected canonical {SUPERSHARE_ORIGIN_ENV}: {canonical:?}"
    );
    canonical.to_owned()
}

fn read_go_env_goflags(root: &Path) -> Result<String, String> {
    let output = build_overlay::go_env_goflags_command(root)
        .output()
        .map_err(|error| format!("Install Go to inspect effective GOFLAGS: {error}"))?;
    build_overlay::parse_go_env_goflags_output(&output)
}

fn ensure_no_conflicting_overlay(root: &Path) {
    let process_goflags = env::var_os("GOFLAGS");
    let effective =
        build_overlay::resolve_effective_goflags(process_goflags.as_deref(), || {
            read_go_env_goflags(root)
        })
        .unwrap_or_else(|error| {
            panic!(
                "Failed to inspect effective GOFLAGS before injecting {SUPERSHARE_ORIGIN_ENV} -overlay: {error}"
            )
        });
    assert!(
        !build_overlay::goflags_sets_overlay(&effective.value),
        "{SUPERSHARE_ORIGIN_ENV} injects a Go -overlay and cannot be combined with -overlay in {}",
        effective.source.label()
    );
}

fn main() {
    let manifest = PathBuf::from(env::var_os("CARGO_MANIFEST_DIR").expect("manifest directory"));
    let root = manifest.ancestors().nth(3).expect("repository root");
    let target = env::var("TARGET").expect("target");
    assert_eq!(
        env::var("HOST").expect("host"),
        target,
        "Build the Go host on the native desktop target"
    );
    let target_os = env::var("CARGO_CFG_TARGET_OS").expect("target os");
    let target_arch = env::var("CARGO_CFG_TARGET_ARCH").expect("target arch");
    let target_endian = env::var("CARGO_CFG_TARGET_ENDIAN").ok();
    let host_target = HostGoTarget::from_cargo(&target_os, &target_arch, target_endian.as_deref())
        .unwrap_or_else(|| panic!("Unsupported desktop host: {target_os:?}"));
    println!("cargo:rerun-if-env-changed=CC");
    println!("cargo:rerun-if-env-changed=GOENV");
    println!("cargo:rerun-if-env-changed=GOFLAGS");
    for path in [
        "go.mod",
        "go.sum",
        "adapters",
        "connectivity",
        "core",
        "engine",
        "deploy/network/release.go",
        "deploy/network/release.json",
        "host",
        "osfs",
        "relay/protocol",
        "transport",
        "internal",
        "cmd/windshare-host",
        "third_party/pion",
    ] {
        println!("cargo:rerun-if-changed={}", root.join(path).display());
    }
    let output = PathBuf::from(env::var_os("OUT_DIR").expect("build output"));
    let library = output.join(host_target.library_name);
    println!("cargo:rerun-if-env-changed={SUPERSHARE_ORIGIN_ENV}");
    // Intentionally keep caller GOENV active so developer `go env -w` settings
    // (GOPROXY, module/build caches, CC, GOFLAGS) keep working in local builds;
    // outer release harnesses enforce GOENV=off via inherited environment.
    // Disable VCS stamping because the host library does not embed buildinfo
    // VCS metadata and `-buildvcs=auto` fails inside containerized worktrees.
    let mut go = Command::new("go");
    go.current_dir(root)
        .env("GOWORK", "off")
        .env("GOTOOLCHAIN", "local")
        .env("CGO_ENABLED", "1")
        .args([
            "build",
            "-trimpath",
            "-buildvcs=false",
            "-buildmode=c-shared",
        ]);
    host_target.apply(&mut go);
    if let Some(origin) = resolve_supershare_origin(root, host_target) {
        ensure_no_conflicting_overlay(root);
        // Inject via an OUT_DIR overlay instead of `-ldflags=-X=...` so
        // caller-supplied `-ldflags` in GOFLAGS (e.g. `-s -w` or hardening
        // `-extldflags`) are preserved rather than silently overwritten.
        let overlay = build_overlay::write_origin_overlay(&output, &origin);
        go.arg("-overlay").arg(&overlay);
    }
    let status = go
        .arg("-o")
        .arg(&library)
        .arg("./cmd/windshare-host")
        .status()
        .expect("Install Go and a C compiler (MinGW-w64 GCC on Windows)");
    assert!(status.success(), "Go host build failed");
}
