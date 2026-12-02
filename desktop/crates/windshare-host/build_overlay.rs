use std::{
    fmt::Write as _,
    fs,
    path::{Path, PathBuf},
};

const OVERLAY_VIRTUAL_GO_FILE: &str = "cmd/windshare-host/supershare_origin_override.go";
const OVERLAY_GO_FILENAME: &str = "supershare_origin_override.go";
const OVERLAY_JSON_FILENAME: &str = "supershare_origin_overlay.json";

/// Detects `-overlay` / `--overlay` in `GOFLAGS` using Go's `quoted.Split`
/// tokenizing rules so we fail fast instead of silently shadowing a caller's
/// custom overlay when `WINDSHARE_SUPERSHARE_ORIGIN` injects its own overlay.
pub fn goflags_sets_overlay(raw: &str) -> bool {
    let mut rest = raw;
    while let Some((token, remaining)) = next_goflag_token(rest) {
        if is_overlay_flag(token) {
            return true;
        }
        rest = remaining;
    }
    false
}

/// Writes a Cargo `OUT_DIR`-contained Go overlay that overrides
/// `main.superShareOrigin` at package init time, avoiding `-ldflags=-X=...`
/// which Go's `PerPackageFlag` semantics would use to silently overwrite
/// caller-provided `-ldflags` in `GOFLAGS`.
pub fn write_origin_overlay(out_dir: &Path, origin: &str) -> PathBuf {
    let override_go = out_dir.join(OVERLAY_GO_FILENAME);
    let override_go_str = override_go
        .to_str()
        .expect("Cargo OUT_DIR must be valid UTF-8 for Go -overlay");
    fs::write(&override_go, render_origin_override_go(origin))
        .expect("write SuperShare origin overlay Go source");
    let overlay_json = out_dir.join(OVERLAY_JSON_FILENAME);
    fs::write(&overlay_json, render_overlay_json(override_go_str))
        .expect("write SuperShare origin Go overlay manifest");
    overlay_json
}

fn next_goflag_token(input: &str) -> Option<(&str, &str)> {
    let trimmed = input.trim_start_matches([' ', '\t', '\n', '\r']);
    let first = *trimmed.as_bytes().first()?;
    if matches!(first, b'"' | b'\'') {
        let rest = &trimmed[1..];
        // Unterminated quotes are left for `go build` to diagnose natively.
        let end = rest.find(char::from(first))?;
        return Some((&rest[..end], &rest[end + 1..]));
    }
    let end = trimmed
        .find([' ', '\t', '\n', '\r'])
        .unwrap_or(trimmed.len());
    Some((&trimmed[..end], &trimmed[end..]))
}

fn is_overlay_flag(token: &str) -> bool {
    let Some(rest) = token.strip_prefix('-') else {
        return false;
    };
    let rest = rest.strip_prefix('-').unwrap_or(rest);
    let name = rest.split_once('=').map_or(rest, |(name, _)| name);
    name == "overlay"
}

fn render_origin_override_go(origin: &str) -> String {
    // Setting the package variable in init() gives WINDSHARE_SUPERSHARE_ORIGIN
    // deterministic precedence over ambient `-ldflags=-X=...` without changing
    // `cmd/windshare-host/main.go` or breaking standalone `go build -ldflags`.
    format!(
        "package main\n\nfunc init() {{\n\tsuperShareOrigin = {}\n}}\n",
        encode_json_string(origin),
    )
}

pub fn render_overlay_json(backing_file: &str) -> String {
    format!(
        "{{\"Replace\":{{{}:{}}}}}\n",
        encode_json_string(OVERLAY_VIRTUAL_GO_FILE),
        encode_json_string(backing_file),
    )
}

fn encode_json_string(value: &str) -> String {
    let mut encoded = String::with_capacity(value.len() + 2);
    encoded.push('"');
    for ch in value.chars() {
        match ch {
            '"' => encoded.push_str("\\\""),
            '\\' => encoded.push_str("\\\\"),
            '\u{08}' => encoded.push_str("\\b"),
            '\u{0C}' => encoded.push_str("\\f"),
            '\n' => encoded.push_str("\\n"),
            '\r' => encoded.push_str("\\r"),
            '\t' => encoded.push_str("\\t"),
            ch if (ch as u32) < 0x20 => {
                let _ = write!(encoded, "\\u{:04x}", ch as u32);
            }
            ch => encoded.push(ch),
        }
    }
    encoded.push('"');
    encoded
}
