use crate::build_overlay::{goflags_sets_overlay, render_overlay_json, write_origin_overlay};
use serde_json::Value;
use std::{
    env, fs,
    path::{Path, PathBuf},
    process,
    sync::atomic::{AtomicU64, Ordering},
};

struct TempDir(PathBuf);

impl TempDir {
    fn new(prefix: &str) -> Self {
        static COUNTER: AtomicU64 = AtomicU64::new(0);
        let id = COUNTER.fetch_add(1, Ordering::Relaxed);
        let path = env::temp_dir().join(format!("{prefix}-{}-{id}", process::id()));
        fs::create_dir_all(&path).expect("create temp test directory");
        Self(path)
    }

    fn path(&self) -> &Path {
        &self.0
    }
}

impl Drop for TempDir {
    fn drop(&mut self) {
        let _ = fs::remove_dir_all(&self.0);
    }
}

#[test]
fn goflags_overlay_detection_matches_go_quoted_flag_rules() {
    for conflicting in [
        "-overlay=custom.json",
        "--overlay=custom.json",
        "-overlay",
        "--overlay",
        "'-ldflags=-s -w' -overlay=custom.json",
        "'-overlay=C:\\path with spaces\\overlay.json'",
        "\"-overlay=C:\\path with spaces\\overlay.json\"",
        "'-ldflags=-s''-overlay=adjacent.json'",
    ] {
        assert!(
            goflags_sets_overlay(conflicting),
            "expected overlay conflict for GOFLAGS={conflicting:?}"
        );
    }

    for non_conflicting in [
        "",
        "   \t\r\n  ",
        "-modcacherw",
        "-ldflags=-s",
        "'-ldflags=-s -w'",
        "-ldflags=all=-s",
        "-ldflags=-X=main.example=-overlay",
        "'-ldflags=-X=main.example=-overlay=foo.json'",
        "---overlay=invalid.json",
        "-overlayx=other.json",
        "'unterminated -overlay=ignored.json",
    ] {
        assert!(
            !goflags_sets_overlay(non_conflicting),
            "unexpected overlay conflict for GOFLAGS={non_conflicting:?}"
        );
    }
}

#[test]
fn render_overlay_json_escapes_special_and_control_characters() {
    let tricky_path = "C:\\dir with \"quotes\"\\line\n\r\t\u{08}\u{0C}\u{01}\\中文\\override.go";
    let rendered = render_overlay_json(tricky_path);
    let parsed: Value = serde_json::from_str(&rendered).expect("valid overlay JSON");
    assert_eq!(
        parsed["Replace"]["cmd/windshare-host/supershare_origin_override.go"].as_str(),
        Some(tricky_path),
    );
}

#[test]
fn write_origin_overlay_emits_valid_go_source_and_json_manifest() {
    let dir = TempDir::new("windshare-host-overlay-test");
    let nested = dir.path().join("path with spaces & 中文");
    fs::create_dir_all(&nested).expect("create nested dir");

    let manifest_path = write_origin_overlay(&nested, "https://custom.example:8443");
    let manifest_raw = fs::read_to_string(&manifest_path).expect("read overlay manifest");
    let manifest: Value = serde_json::from_str(&manifest_raw).expect("valid overlay JSON");

    let expected_go_path = nested.join("supershare_origin_override.go");
    assert_eq!(
        manifest["Replace"]["cmd/windshare-host/supershare_origin_override.go"].as_str(),
        expected_go_path.to_str(),
    );

    let go_source = fs::read_to_string(&expected_go_path).expect("read overlay Go source");
    assert_eq!(
        go_source,
        "package main\n\nfunc init() {\n\tsuperShareOrigin = \"https://custom.example:8443\"\n}\n",
    );

    let disabled_manifest = write_origin_overlay(&nested, "");
    assert_eq!(disabled_manifest, manifest_path);
    let disabled_source = fs::read_to_string(&expected_go_path).expect("read disabled Go source");
    assert_eq!(
        disabled_source,
        "package main\n\nfunc init() {\n\tsuperShareOrigin = \"\"\n}\n",
    );
}
