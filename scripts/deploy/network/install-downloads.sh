#!/usr/bin/env bash
set -euo pipefail

[[ $(id -u) == 0 ]] || { echo 'Root privileges required' >&2; exit 2; }
mode=${1:?usage: windshare-install-downloads <install <vX.Y.Z> <stage_dir> <sums_sha256> | activate <vX.Y.Z>>}
shift

readonly root=/srv/windshare
readonly retain_versions=3
install -d -m 0755 "$root/downloads"
exec 9>/run/lock/windshare-downloads.lock
flock 9

stage=""
trap 'rm -rf -- ${stage:+"$stage"}' EXIT
# Stage outside /srv/windshare/downloads on the same filesystem so partial uploads
# are never web-reachable while os.rename/os.replace stay atomic.
stage=$(mktemp -d "$root/.downloads-stage.XXXXXXXX")

python3 - "$mode" "$root/downloads" "$stage" "$retain_versions" "$@" <<'PY'
import hashlib
import json
import os
import pathlib
import re
import shutil
import sys

VERSION_RE = re.compile(r"^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$")
SHA256_RE = re.compile(r"^[0-9a-f]{64}$")
SAFE_NAME_RE = re.compile(r"^[a-zA-Z0-9][a-zA-Z0-9._-]{0,179}$")
CHECKSUM_LINE_RE = re.compile(r"^([0-9a-fA-F]{64})\s+\*?(.+)$")


def fail(message: str, code: int = 1) -> None:
    print(f"windshare-install-downloads: {message}", file=sys.stderr)
    raise SystemExit(code)


def sha256_file(path: pathlib.Path) -> str:
    digest = hashlib.sha256()
    with path.open("rb") as handle:
        while True:
            chunk = handle.read(1024 * 1024)
            if not chunk:
                break
            digest.update(chunk)
    return digest.hexdigest()


def copy_regular_file(src: pathlib.Path, dst: pathlib.Path) -> None:
    if src.is_symlink() or not src.is_file():
        fail(f"Expected regular file: {src.name}")
    with src.open("rb") as reader, dst.open("wb") as writer:
        shutil.copyfileobj(reader, writer, length=1024 * 1024)
    os.chmod(dst, 0o644)


def parse_client_checksums(version: str, text: str) -> dict[str, str]:
    client_entries: dict[str, str] = {}
    seen: set[str] = set()
    source_bundle = f"windshare-{version}-source.zip"
    cli_prefix = f"windshare-{version}-"
    desktop_prefix = f"windshare-desktop-{version}-"
    for raw_line in text.splitlines():
        line = raw_line.strip()
        if not line:
            continue
        match = CHECKSUM_LINE_RE.match(line)
        if not match:
            fail(f"Malformed SHA256SUMS line: {line}")
        digest = match.group(1).lower()
        filename = match.group(2).strip()
        if not SAFE_NAME_RE.match(filename) or filename in (".", ".."):
            fail(f"Unsafe filename in SHA256SUMS: {filename}")
        if filename in seen:
            fail(f"Duplicate SHA256SUMS entry: {filename}")
        seen.add(filename)
        if filename == source_bundle:
            continue
        if filename.startswith(cli_prefix) or filename.startswith(desktop_prefix):
            client_entries[filename] = digest
    if not client_entries:
        fail(f"No client download entries found in SHA256SUMS for {version}")
    return client_entries


def publish_version_dir(staged_version: pathlib.Path, target_dir: pathlib.Path, stage_root: pathlib.Path) -> None:
    if target_dir.is_symlink() or (target_dir.exists() and not target_dir.is_dir()):
        target_dir.unlink()
    if not target_dir.exists():
        os.rename(staged_version, target_dir)
        return
    # Update an already-published version in place via per-file atomic replace so
    # concurrent downloads never observe a missing version directory.
    os.chmod(target_dir, 0o755)
    expected_names = set()
    for src_entry in staged_version.iterdir():
        expected_names.add(src_entry.name)
        dst_entry = target_dir / src_entry.name
        if dst_entry.is_dir() and not dst_entry.is_symlink():
            shutil.rmtree(dst_entry)
        staged_file = stage_root / f"f.{os.getpid()}.{src_entry.name}"
        os.rename(src_entry, staged_file)
        os.replace(staged_file, dst_entry)
    for existing in list(target_dir.iterdir()):
        if existing.name not in expected_names:
            if existing.is_dir() and not existing.is_symlink():
                shutil.rmtree(existing)
            else:
                existing.unlink()


def write_pointer_file(downloads_dir: pathlib.Path, stage_root: pathlib.Path, name: str, content: str) -> None:
    staged = stage_root / f"ptr.{os.getpid()}.{name}"
    staged.write_text(content, encoding="utf-8")
    os.chmod(staged, 0o644)
    os.replace(staged, downloads_dir / name)


def publish_pointers(downloads_dir: pathlib.Path, stage_root: pathlib.Path, version: str, files: list[str]) -> None:
    manifest = {"version": version, "files": sorted(files)}
    manifest_text = json.dumps(manifest, indent=2) + "\n"
    # Publish manifest.json and latest only after <version>/ is fully committed on disk.
    write_pointer_file(downloads_dir, stage_root, "manifest.json", manifest_text)
    write_pointer_file(downloads_dir, stage_root, "latest", f"{version}\n")


def prune_versions(downloads_dir: pathlib.Path, active_version: str, retain: int) -> tuple[int, int]:
    older = [
        entry
        for entry in downloads_dir.iterdir()
        if not entry.is_symlink()
        and entry.is_dir()
        and VERSION_RE.match(entry.name)
        and entry.name != active_version
    ]
    older.sort(key=lambda entry: entry.stat().st_mtime_ns, reverse=True)
    keep_count = max(retain - 1, 0)
    removed = 0
    for stale in older[keep_count:]:
        shutil.rmtree(stale)
        removed += 1
    retained = 1 + min(len(older), keep_count)
    return retained, removed


def run_install(downloads_dir: pathlib.Path, stage_root: pathlib.Path, retain: int, args: list[str]) -> None:
    if len(args) != 3:
        fail("install requires <vX.Y.Z> <stage_dir> <sums_sha256>", code=2)
    version, stage_dir_arg, expected_sums_sha = args
    if not VERSION_RE.match(version):
        fail(f"Invalid release version: {version}", code=2)
    if not SHA256_RE.match(expected_sums_sha):
        fail("Invalid SHA256SUMS digest", code=2)
    src_dir = pathlib.Path(stage_dir_arg)
    if src_dir.is_symlink() or not src_dir.is_dir():
        fail(f"Staging directory not found: {stage_dir_arg}", code=2)

    staged_version = stage_root / version
    staged_version.mkdir(mode=0o755)
    os.chmod(staged_version, 0o755)

    # Copy SHA256SUMS into the root-owned staging directory first and verify its
    # digest there so an unprivileged uploader cannot swap files after verification.
    staged_sums = staged_version / "SHA256SUMS"
    copy_regular_file(src_dir / "SHA256SUMS", staged_sums)
    actual_sums_sha = sha256_file(staged_sums)
    if actual_sums_sha != expected_sums_sha:
        fail(f"SHA256SUMS checksum mismatch (expected {expected_sums_sha}, got {actual_sums_sha})")

    client_checksums = parse_client_checksums(version, staged_sums.read_text(encoding="utf-8"))
    for filename, expected_sha in sorted(client_checksums.items()):
        staged_asset = staged_version / filename
        copy_regular_file(src_dir / filename, staged_asset)
        actual_sha = sha256_file(staged_asset)
        if actual_sha != expected_sha:
            fail(f"Asset checksum mismatch for {filename} (expected {expected_sha}, got {actual_sha})")

    target_dir = downloads_dir / version
    publish_version_dir(staged_version, target_dir, stage_root)
    os.utime(target_dir, None)
    publish_pointers(downloads_dir, stage_root, version, list(client_checksums.keys()))
    retained, pruned = prune_versions(downloads_dir, version, retain)
    print(
        f"event=downloads_installed version={version} assets={len(client_checksums)} "
        f"retained={retained} pruned={pruned}"
    )


def run_activate(downloads_dir: pathlib.Path, stage_root: pathlib.Path, args: list[str]) -> None:
    if len(args) != 1:
        fail("activate requires <vX.Y.Z>", code=2)
    version = args[0]
    if not VERSION_RE.match(version):
        fail(f"Invalid release version: {version}", code=2)
    target_dir = downloads_dir / version
    if target_dir.is_symlink() or not target_dir.is_dir():
        fail(f"Retained version not found: {version}")
    sums_path = target_dir / "SHA256SUMS"
    if sums_path.is_symlink() or not sums_path.is_file():
        fail(f"Retained version missing SHA256SUMS: {version}")
    client_checksums = parse_client_checksums(version, sums_path.read_text(encoding="utf-8"))
    for filename, expected_sha in sorted(client_checksums.items()):
        asset_path = target_dir / filename
        if asset_path.is_symlink() or not asset_path.is_file():
            fail(f"Retained version missing asset {filename}")
        actual_sha = sha256_file(asset_path)
        if actual_sha != expected_sha:
            fail(f"Retained asset checksum mismatch for {filename}")
    os.utime(target_dir, None)
    publish_pointers(downloads_dir, stage_root, version, list(client_checksums.keys()))
    print(f"event=downloads_activated version={version} assets={len(client_checksums)}")


mode = sys.argv[1]
downloads_dir = pathlib.Path(sys.argv[2]).resolve()
stage_root = pathlib.Path(sys.argv[3]).resolve()
retain = int(sys.argv[4])
extra_args = sys.argv[5:]

if mode == "install":
    run_install(downloads_dir, stage_root, retain, extra_args)
elif mode == "activate":
    run_activate(downloads_dir, stage_root, extra_args)
else:
    fail(f"Unknown command: {mode}", code=2)
PY
