mod build_overlay;

use std::{
    env,
    path::{Path, PathBuf},
    process::Command,
};

const SUPERSHARE_ORIGIN_ENV: &str = "WINDSHARE_SUPERSHARE_ORIGIN";

fn resolve_supershare_origin(root: &Path) -> Option<String> {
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
    Some(validate_supershare_origin(root, &origin))
}

fn validate_supershare_origin(root: &Path, raw: &str) -> String {
    // Delegate validation to Go's engine/supershare parser so build-time checks
    // stay strictly aligned with runtime origin rules (including IDNA and IPv6)
    // without adding Rust build-dependencies or duplicating URL logic.
    let output = Command::new("go")
        .current_dir(root)
        .env("GOWORK", "off")
        .env("GOTOOLCHAIN", "local")
        .env("CGO_ENABLED", "0")
        .env_remove("GOFLAGS")
        .args(["run", "./cmd/windshare-host/internal/origincheck"])
        .arg(raw)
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

fn main() {
    let manifest = PathBuf::from(env::var_os("CARGO_MANIFEST_DIR").expect("manifest directory"));
    let root = manifest.ancestors().nth(3).expect("repository root");
    let target = env::var("TARGET").expect("target");
    assert_eq!(
        env::var("HOST").expect("host"),
        target,
        "Build the Go host on the native desktop target"
    );
    let name = match env::var("CARGO_CFG_TARGET_OS").as_deref() {
        Ok("windows") => "windshare_host.dll",
        Ok("macos") => "libwindshare_host.dylib",
        Ok("linux") => "libwindshare_host.so",
        other => panic!("Unsupported desktop host: {other:?}"),
    };
    println!("cargo:rerun-if-env-changed=CC");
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
    let library = output.join(name);
    println!("cargo:rerun-if-env-changed={SUPERSHARE_ORIGIN_ENV}");
    let mut go = Command::new("go");
    go.current_dir(root)
        .env("GOWORK", "off")
        .env("GOTOOLCHAIN", "local")
        .env("CGO_ENABLED", "1")
        .args(["build", "-trimpath", "-buildmode=c-shared"]);
    if let Some(origin) = resolve_supershare_origin(root) {
        if let Some(goflags) = env::var_os("GOFLAGS")
            && goflags
                .to_str()
                .is_some_and(build_overlay::goflags_sets_overlay)
        {
            panic!(
                "{SUPERSHARE_ORIGIN_ENV} injects a Go -overlay and cannot be combined with -overlay in GOFLAGS"
            );
        }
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
