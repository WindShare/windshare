use crate::build_overlay::{
    EffectiveGoflags, GoflagsSource, go_env_goflags_command, goflags_sets_overlay,
    parse_go_env_goflags_output, render_overlay_json, resolve_effective_goflags,
    write_origin_overlay,
};
use serde_json::Value;
use std::{
    borrow::Cow,
    env,
    ffi::OsStr,
    fs,
    path::{Path, PathBuf},
    process::{self, ExitStatus, Output},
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

fn exit_status(code: u8) -> ExitStatus {
    #[cfg(unix)]
    {
        use std::os::unix::process::ExitStatusExt;
        ExitStatus::from_raw(i32::from(code) << 8)
    }
    #[cfg(windows)]
    {
        use std::os::windows::process::ExitStatusExt;
        ExitStatus::from_raw(u32::from(code))
    }
}

#[test]
fn resolve_effective_goflags_prefers_non_empty_process_env_including_whitespace() {
    for raw in ["-overlay=custom.json", "-modcacherw", " ", "\t"] {
        let resolved: EffectiveGoflags<'_> =
            resolve_effective_goflags(Some(OsStr::new(raw)), || {
                Err::<String, &str>("go env fallback must not run for non-empty process GOFLAGS")
            })
            .expect("process GOFLAGS wins without fallback");
        assert_eq!(
            resolved,
            EffectiveGoflags {
                value: Cow::Borrowed(raw),
                source: GoflagsSource::ProcessEnv,
            }
        );
        assert_eq!(resolved.source.label(), "GOFLAGS");
    }
    assert!(!goflags_sets_overlay(" "));
}

#[test]
fn resolve_effective_goflags_falls_back_to_go_env_when_absent_or_empty() {
    for process_goflags in [None, Some(OsStr::new(""))] {
        let resolved = resolve_effective_goflags(process_goflags, || {
            Ok::<_, &str>("-overlay=persisted.json".to_owned())
        })
        .expect("go env fallback succeeds");
        assert_eq!(
            resolved,
            EffectiveGoflags {
                value: Cow::Owned("-overlay=persisted.json".to_owned()),
                source: GoflagsSource::GoEnv,
            }
        );
        assert_eq!(resolved.source.label(), "go env GOFLAGS");
        assert!(goflags_sets_overlay(&resolved.value));
    }

    let error = resolve_effective_goflags(None, || Err::<String, _>("probe failed"))
        .expect_err("fallback errors propagate");
    assert_eq!(error, "probe failed");
}

#[cfg(unix)]
#[test]
fn resolve_effective_goflags_detects_overlay_in_non_utf8_process_env() {
    use std::os::unix::ffi::OsStrExt;

    let raw = OsStr::from_bytes(b"-overlay=/tmp/\xff.json");
    let resolved = resolve_effective_goflags(Some(raw), || {
        Err::<String, &str>("go env fallback must not run for non-empty process GOFLAGS")
    })
    .expect("lossy process GOFLAGS resolves");
    assert_eq!(resolved.source, GoflagsSource::ProcessEnv);
    assert!(goflags_sets_overlay(&resolved.value));
}

#[test]
fn parse_go_env_goflags_output_handles_newlines_non_utf8_and_failures() {
    let ok_windows = Output {
        status: exit_status(0),
        stdout: b"-ldflags=-s -overlay=persisted.json\r\n".to_vec(),
        stderr: Vec::new(),
    };
    assert_eq!(
        parse_go_env_goflags_output(&ok_windows).expect("valid output"),
        "-ldflags=-s -overlay=persisted.json"
    );

    let non_utf8 = Output {
        status: exit_status(0),
        stdout: b"-overlay=/tmp/\xff.json\n".to_vec(),
        stderr: Vec::new(),
    };
    let parsed = parse_go_env_goflags_output(&non_utf8).expect("lossy output");
    assert!(goflags_sets_overlay(&parsed));

    let failed_with_stderr = Output {
        status: exit_status(2),
        stdout: Vec::new(),
        stderr: b"go: broken toolchain\n".to_vec(),
    };
    assert_eq!(
        parse_go_env_goflags_output(&failed_with_stderr).expect_err("non-zero status fails"),
        "`go env GOFLAGS` failed: go: broken toolchain"
    );

    let failed_empty_stderr = Output {
        status: exit_status(2),
        stdout: Vec::new(),
        stderr: Vec::new(),
    };
    let message =
        parse_go_env_goflags_output(&failed_empty_stderr).expect_err("non-zero status fails");
    assert!(
        message.starts_with("`go env GOFLAGS` exited with "),
        "unexpected error message: {message}"
    );
}

#[test]
fn go_env_goflags_command_preserves_goenv_and_reads_persisted_goflags() {
    let dir = TempDir::new("windshare-host-goenv-test");
    let env_file = dir.path().join("go.env");
    fs::write(
        &env_file,
        "GOFLAGS='-ldflags=-s -w' -overlay=persisted.json\n",
    )
    .expect("write temp go.env");

    let command = go_env_goflags_command(dir.path());
    let args: Vec<_> = command.get_args().collect();
    assert_eq!(args, [OsStr::new("env"), OsStr::new("GOFLAGS")]);
    let envs: Vec<_> = command.get_envs().collect();
    assert!(envs.contains(&(OsStr::new("GOWORK"), Some(OsStr::new("off")))));
    assert!(envs.contains(&(OsStr::new("GOTOOLCHAIN"), Some(OsStr::new("local")))));
    assert!(
        !envs.iter().any(|(key, _)| *key == OsStr::new("GOENV")),
        "go env probe must preserve caller GOENV"
    );
    assert!(
        !envs.iter().any(|(key, _)| *key == OsStr::new("GOFLAGS")),
        "go env probe must not override caller GOFLAGS"
    );

    // Absent or empty process GOFLAGS falls back to the persisted GOENV entry.
    for process_goflags in [None, Some("")] {
        let mut probe = go_env_goflags_command(dir.path());
        probe.env("GOENV", &env_file);
        match process_goflags {
            Some(value) => {
                probe.env("GOFLAGS", value);
            }
            None => {
                probe.env_remove("GOFLAGS");
            }
        }
        let output = probe.output().expect("run go env GOFLAGS");
        let persisted = parse_go_env_goflags_output(&output).expect("parse go env GOFLAGS");
        assert_eq!(persisted, "'-ldflags=-s -w' -overlay=persisted.json");
        assert!(goflags_sets_overlay(&persisted));
    }

    // Whitespace-only process GOFLAGS suppresses persisted GOENV flags in Go itself.
    let mut suppressed = go_env_goflags_command(dir.path());
    suppressed.env("GOENV", &env_file).env("GOFLAGS", " ");
    let output = suppressed.output().expect("run suppressed go env GOFLAGS");
    let effective = parse_go_env_goflags_output(&output).expect("parse suppressed go env GOFLAGS");
    assert_eq!(effective.trim(), "");
    assert!(!goflags_sets_overlay(&effective));
}
