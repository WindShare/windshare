#!/usr/bin/env bash
set -euo pipefail

readonly usage='usage: windshare-install-downloads <install <vX.Y.Z> <stage_dir> <sums_sha256> | activate <vX.Y.Z>>'
readonly version_re='^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$'
readonly sha256_re='^[0-9a-f]{64}$'

die_usage() {
    printf 'windshare-install-downloads: %s\n' "$1" >&2
    exit 2
}

# Validate CLI syntax before privilege checks, directory creation, flock, or staging.
# Do not stat <stage_dir> here: untrusted paths must only be opened after dropping privileges.
if (( $# < 1 )); then
    die_usage "$usage"
fi
mode=$1
shift
case "$mode" in
    install)
        if (( $# != 3 )); then
            die_usage 'install requires <vX.Y.Z> <stage_dir> <sums_sha256>'
        fi
        [[ $1 =~ $version_re ]] || die_usage "Invalid release version: $1"
        [[ -n $2 ]] || die_usage 'Staging directory must not be empty'
        [[ $3 =~ $sha256_re ]] || die_usage 'Invalid SHA256SUMS digest'
        ;;
    activate)
        if (( $# != 1 )); then
            die_usage 'activate requires <vX.Y.Z>'
        fi
        [[ $1 =~ $version_re ]] || die_usage "Invalid release version: $1"
        ;;
    *)
        die_usage "Unknown command: $mode ($usage)"
        ;;
esac

[[ $(id -u) == 0 ]] || die_usage 'root privileges required'

readonly root=/srv/windshare
readonly retain_versions=3
readonly lock_dir="$root/.locks"
readonly lock_file="$lock_dir/downloads.lock"
readonly lock_wait_secs=60
readonly busy_exit_code=75
install -d -m 0755 "$root" "$root/downloads"
# Keep the deploy lock in a root-private directory so local non-root users
# cannot pre-create it under fs.protected_regular or hold flock(LOCK_EX) via O_RDONLY.
if [[ -L "$lock_dir" ]]; then
    echo "windshare-install-downloads: lock directory must not be a symlink: $lock_dir" >&2
    exit 1
fi
old_umask=$(umask)
umask 077
mkdir -p "$lock_dir"
chmod 0700 "$lock_dir"
if [[ -L "$lock_file" ]]; then
    umask "$old_umask"
    echo "windshare-install-downloads: lock file must not be a symlink: $lock_file" >&2
    exit 1
fi
exec 9>>"$lock_file"
umask "$old_umask"
chmod 0600 "$lock_file"
if ! flock -w "$lock_wait_secs" 9; then
    printf 'event=downloads_lock_busy lock=%s wait_secs=%s\n' "$lock_file" "$lock_wait_secs" >&2
    exit "$busy_exit_code"
fi

stage=""
trap 'rm -rf -- ${stage:+"$stage"}' EXIT
# Stage outside /srv/windshare/downloads on the same filesystem so partial uploads
# are never web-reachable while os.rename/os.replace stay atomic.
stage=$(mktemp -d "$root/.downloads-stage.XXXXXXXX")

# Isolate Python from the sudo-inherited cwd, PYTHON* env vars, and user site-packages
# while keeping cwd intact so operators can still pass a relative <stage_dir>.
python3 -I - "$mode" "$root/downloads" "$stage" "$retain_versions" "$@" <<'PY'
import contextlib
import dataclasses
import errno
import hashlib
import json
import os
import pathlib
import pwd
import re
import shutil
import stat
import sys

VERSION_RE = re.compile(r"^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$")
SHA256_RE = re.compile(r"^[0-9a-f]{64}$")
SAFE_NAME_RE = re.compile(r"^[a-zA-Z0-9][a-zA-Z0-9._-]{0,179}$")
CHECKSUM_LINE_RE = re.compile(r"^([0-9a-fA-F]{64})\s+\*?(.+)$")

COPY_CHUNK_BYTES = 1024 * 1024
MAX_CHECKSUMS_BYTES = 1024 * 1024
MAX_ASSET_BYTES = 512 * 1024 * 1024
MAX_RELEASE_TOTAL_BYTES = 4 * 1024 * 1024 * 1024
MAX_RELEASE_ASSETS = 128
O_CLOEXEC = getattr(os, "O_CLOEXEC", 0)


def fail(message: str, code: int = 1) -> None:
    print(f"windshare-install-downloads: {message}", file=sys.stderr)
    raise SystemExit(code)


@dataclasses.dataclass(frozen=True)
class InvokingCredentials:
    uid: int
    gid: int
    username: str | None


def _parse_non_negative_id(raw: str, name: str) -> int:
    if not re.fullmatch(r"[0-9]+", raw):
        fail(f"Invalid {name} environment value: {raw!r}", code=2)
    return int(raw)


def resolve_invoking_credentials(
    *,
    euid: int | None = None,
    ruid: int | None = None,
    rgid: int | None = None,
    env=None,
    lookup_passwd=pwd.getpwuid,
) -> InvokingCredentials | None:
    # Only drop privileges when running as root on behalf of a non-root caller (sudo/setuid).
    # Direct root runs and non-root unit tests keep their existing identity.
    effective_uid = os.geteuid() if euid is None else euid
    if effective_uid != 0:
        return None
    environ = os.environ if env is None else env
    raw_sudo_uid = environ.get("SUDO_UID")
    if raw_sudo_uid is not None:
        uid = _parse_non_negative_id(raw_sudo_uid, "SUDO_UID")
        if uid == 0:
            return None
        raw_sudo_gid = environ.get("SUDO_GID")
        if raw_sudo_gid is not None:
            gid = _parse_non_negative_id(raw_sudo_gid, "SUDO_GID")
            try:
                username = lookup_passwd(uid).pw_name
            except KeyError:
                username = None
            return InvokingCredentials(uid=uid, gid=gid, username=username)
        try:
            pw_entry = lookup_passwd(uid)
        except KeyError:
            fail(f"Cannot resolve primary GID for SUDO_UID={uid}", code=2)
        return InvokingCredentials(uid=uid, gid=pw_entry.pw_gid, username=pw_entry.pw_name)

    real_uid = os.getuid() if ruid is None else ruid
    if real_uid == 0:
        return None
    real_gid = os.getgid() if rgid is None else rgid
    try:
        username = lookup_passwd(real_uid).pw_name
    except KeyError:
        username = None
    return InvokingCredentials(uid=real_uid, gid=real_gid, username=username)


@contextlib.contextmanager
def as_invoking_user(
    creds: InvokingCredentials | None,
    *,
    geteuid=os.geteuid,
    getegid=os.getegid,
    getgroups=os.getgroups,
    initgroups=os.initgroups,
    setgroups=os.setgroups,
    setegid=os.setegid,
    seteuid=os.seteuid,
):
    # Open untrusted staging directories and files under the caller's own UID/GID/groups
    # so the kernel enforces DAC permissions and root cannot be used as a file-probe oracle.
    if creds is None:
        yield
        return
    saved_euid = geteuid()
    saved_egid = getegid()
    saved_groups = getgroups()
    try:
        if creds.username is not None:
            initgroups(creds.username, creds.gid)
        else:
            setgroups([creds.gid])
        setegid(creds.gid)
        seteuid(creds.uid)
        yield
    finally:
        seteuid(saved_euid)
        setegid(saved_egid)
        setgroups(saved_groups)


def open_directory_no_follow(path: pathlib.Path, label: str, *, error_code: int = 1) -> int:
    # Pin the directory FD without following a leaf symlink or blocking on a swapped FIFO.
    flags = os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW | os.O_NONBLOCK | O_CLOEXEC
    try:
        return os.open(path, flags)
    except OSError as exc:
        if exc.errno in (errno.ELOOP, errno.ENOTDIR):
            fail(f"{label} must be a non-symlink directory: {path}", code=error_code)
        if exc.errno == errno.ENOENT:
            fail(f"{label} not found: {path}", code=error_code)
        fail(f"Cannot open {label} {path}: {exc.strerror or exc}", code=error_code)


def open_regular_stream_in_dir(dir_fd: int, filename: str, label: str):
    # Open relative to the pinned dir_fd without following symlinks or blocking on FIFOs/devices,
    # then verify the opened handle is a regular file to eliminate stat-then-open TOCTOU races.
    flags = os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK | O_CLOEXEC
    try:
        fd = os.open(filename, flags, dir_fd=dir_fd)
    except OSError as exc:
        if exc.errno == errno.ELOOP:
            fail(f"{label} must not be a symlink: {filename}")
        if exc.errno == errno.ENOENT:
            fail(f"Missing {label}: {filename}")
        fail(f"Cannot open {label} {filename}: {exc.strerror or exc}")
    try:
        st = os.fstat(fd)
        if not stat.S_ISREG(st.st_mode):
            fail(f"Expected regular file for {label}: {filename}")
        return os.fdopen(fd, "rb")
    except BaseException:
        os.close(fd)
        raise


def _stream_regular_in_dir(
    dir_fd: int,
    filename: str,
    *,
    label: str,
    max_file_bytes: int,
    max_remaining_total_bytes: int | None = None,
    dst: pathlib.Path | None = None,
    invoking_creds: InvokingCredentials | None = None,
) -> tuple[str, int]:
    with as_invoking_user(invoking_creds):
        reader = open_regular_stream_in_dir(dir_fd, filename, label)
    with reader:
        file_size = os.fstat(reader.fileno()).st_size
        if file_size > max_file_bytes:
            fail(f"{label} exceeds maximum size ({max_file_bytes} bytes): {filename}")
        if max_remaining_total_bytes is not None and file_size > max_remaining_total_bytes:
            fail(f"Release exceeds maximum total size ({MAX_RELEASE_TOTAL_BYTES} bytes) at {filename}")

        effective_limit = (
            min(max_file_bytes, max_remaining_total_bytes)
            if max_remaining_total_bytes is not None
            else max_file_bytes
        )
        digest = hashlib.sha256()
        total = 0

        writer = None
        if dst is not None:
            dst_flags = os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW | O_CLOEXEC
            dst_fd = os.open(dst, dst_flags, 0o644)
            try:
                writer = os.fdopen(dst_fd, "wb")
            except BaseException:
                os.close(dst_fd)
                raise

        try:
            while True:
                remaining = effective_limit - total
                chunk = reader.read(min(COPY_CHUNK_BYTES, remaining + 1))
                if not chunk:
                    break
                total += len(chunk)
                if total > max_file_bytes:
                    fail(f"{label} exceeds maximum size ({max_file_bytes} bytes): {filename}")
                if max_remaining_total_bytes is not None and total > max_remaining_total_bytes:
                    fail(f"Release exceeds maximum total size ({MAX_RELEASE_TOTAL_BYTES} bytes) at {filename}")
                digest.update(chunk)
                if writer is not None:
                    writer.write(chunk)
            if writer is not None:
                # Apply mode on the open handle so root's umask cannot make published assets unreadable.
                os.fchmod(writer.fileno(), 0o644)
        finally:
            if writer is not None:
                writer.close()

        return digest.hexdigest(), total


def copy_and_hash_regular_in_dir(
    dir_fd: int,
    filename: str,
    dst: pathlib.Path,
    *,
    label: str,
    max_file_bytes: int,
    max_remaining_total_bytes: int | None = None,
    invoking_creds: InvokingCredentials | None = None,
) -> tuple[str, int]:
    return _stream_regular_in_dir(
        dir_fd,
        filename,
        label=label,
        max_file_bytes=max_file_bytes,
        max_remaining_total_bytes=max_remaining_total_bytes,
        dst=dst,
        invoking_creds=invoking_creds,
    )


def hash_regular_in_dir(
    dir_fd: int,
    filename: str,
    *,
    label: str,
    max_file_bytes: int,
    max_remaining_total_bytes: int | None = None,
) -> tuple[str, int]:
    return _stream_regular_in_dir(
        dir_fd,
        filename,
        label=label,
        max_file_bytes=max_file_bytes,
        max_remaining_total_bytes=max_remaining_total_bytes,
    )


def read_bounded_text_in_dir(dir_fd: int, filename: str, *, label: str, max_bytes: int) -> str:
    with open_regular_stream_in_dir(dir_fd, filename, label) as reader:
        if os.fstat(reader.fileno()).st_size > max_bytes:
            fail(f"{label} exceeds maximum size ({max_bytes} bytes): {filename}")
        data = reader.read(max_bytes + 1)
        if len(data) > max_bytes:
            fail(f"{label} exceeds maximum size ({max_bytes} bytes): {filename}")
    try:
        return data.decode("utf-8")
    except UnicodeDecodeError:
        fail(f"{label} is not valid UTF-8: {filename}")


def parse_client_checksums(version: str, text: str) -> dict[str, str]:
    client_entries: dict[str, str] = {}
    seen: set[str] = set()
    client_prefixes = (f"windshare-cli-{version}-", f"windshare-desktop-{version}-")
    # Reinstall and activate must preserve retained CLI archives without mirroring source bundles.
    legacy_cli = re.compile(rf"windshare-{re.escape(version)}-(?:darwin|linux|windows)-(?:amd64|arm64)\.(?:tar\.gz|zip)")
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
        if filename.startswith(client_prefixes) or legacy_cli.fullmatch(filename):
            if len(client_entries) >= MAX_RELEASE_ASSETS:
                fail(f"Too many client download entries in SHA256SUMS (max {MAX_RELEASE_ASSETS})")
            client_entries[filename] = digest
    if not client_entries:
        fail(f"No client download entries found in SHA256SUMS for {version}")
    return client_entries


def require_compatible_frontend(downloads_dir: pathlib.Path, version: str, files: dict[str, str]) -> None:
    # A fresh host can seed downloads before its first frontend. Legacy web
    # switches hold downloads.lock from their own layout check through promotion.
    current = downloads_dir.parent / "current"
    if not current.exists() or not any(name.startswith(f"windshare-cli-{version}-") for name in files):
        return
    layout = current / "web/release-layout"
    if not layout.is_file() or layout.read_bytes().rstrip(b"\n") != b"windshare-cli":
        fail(f"event=downloads_layout_incompatible version={version}\nDeploy the new frontend before activating this mirror.")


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
        and VERSION_RE.fullmatch(entry.name)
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


def run_install(
    downloads_dir: pathlib.Path,
    stage_root: pathlib.Path,
    retain: int,
    args: list[str],
    *,
    invoking_creds: InvokingCredentials | None = None,
) -> None:
    if len(args) != 3:
        fail("install requires <vX.Y.Z> <stage_dir> <sums_sha256>", code=2)
    version, stage_dir_arg, expected_sums_sha = args
    if not VERSION_RE.fullmatch(version):
        fail(f"Invalid release version: {version}", code=2)
    if not stage_dir_arg:
        fail("Staging directory must not be empty", code=2)
    if not SHA256_RE.fullmatch(expected_sums_sha):
        fail("Invalid SHA256SUMS digest", code=2)

    with as_invoking_user(invoking_creds):
        src_dir_fd = open_directory_no_follow(pathlib.Path(stage_dir_arg), "Staging directory", error_code=2)
    try:
        staged_version = stage_root / version
        staged_version.mkdir(mode=0o755)
        os.chmod(staged_version, 0o755)

        # Copy SHA256SUMS and every asset through the pinned dir_fd while hashing in a single
        # bounded pass so an unprivileged uploader cannot swap files during or after verification.
        staged_sums = staged_version / "SHA256SUMS"
        actual_sums_sha, _ = copy_and_hash_regular_in_dir(
            src_dir_fd,
            "SHA256SUMS",
            staged_sums,
            label="SHA256SUMS",
            max_file_bytes=MAX_CHECKSUMS_BYTES,
            invoking_creds=invoking_creds,
        )
        if actual_sums_sha != expected_sums_sha:
            fail(f"SHA256SUMS checksum mismatch (expected {expected_sums_sha}, got {actual_sums_sha})")

        try:
            sums_text = staged_sums.read_text(encoding="utf-8")
        except UnicodeDecodeError:
            fail("SHA256SUMS is not valid UTF-8")
        client_checksums = parse_client_checksums(version, sums_text)
        require_compatible_frontend(downloads_dir, version, client_checksums)

        total_bytes = 0
        for filename, expected_sha in sorted(client_checksums.items()):
            staged_asset = staged_version / filename
            actual_sha, copied = copy_and_hash_regular_in_dir(
                src_dir_fd,
                filename,
                staged_asset,
                label="Asset",
                max_file_bytes=MAX_ASSET_BYTES,
                max_remaining_total_bytes=MAX_RELEASE_TOTAL_BYTES - total_bytes,
                invoking_creds=invoking_creds,
            )
            total_bytes += copied
            if actual_sha != expected_sha:
                fail(f"Asset checksum mismatch for {filename} (expected {expected_sha}, got {actual_sha})")
    finally:
        os.close(src_dir_fd)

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
    if not VERSION_RE.fullmatch(version):
        fail(f"Invalid release version: {version}", code=2)
    target_dir = downloads_dir / version
    target_dir_fd = open_directory_no_follow(target_dir, f"Retained version {version}", error_code=1)
    try:
        sums_text = read_bounded_text_in_dir(
            target_dir_fd,
            "SHA256SUMS",
            label="Retained SHA256SUMS",
            max_bytes=MAX_CHECKSUMS_BYTES,
        )
        client_checksums = parse_client_checksums(version, sums_text)
        require_compatible_frontend(downloads_dir, version, client_checksums)
        total_bytes = 0
        for filename, expected_sha in sorted(client_checksums.items()):
            actual_sha, size = hash_regular_in_dir(
                target_dir_fd,
                filename,
                label="Retained asset",
                max_file_bytes=MAX_ASSET_BYTES,
                max_remaining_total_bytes=MAX_RELEASE_TOTAL_BYTES - total_bytes,
            )
            total_bytes += size
            if actual_sha != expected_sha:
                fail(f"Retained asset checksum mismatch for {filename}")
    finally:
        os.close(target_dir_fd)
    os.utime(target_dir, None)
    publish_pointers(downloads_dir, stage_root, version, list(client_checksums.keys()))
    print(f"event=downloads_activated version={version} assets={len(client_checksums)}")


def main(argv: list[str]) -> None:
    if len(argv) < 4:
        fail("Expected <mode> <downloads_dir> <stage_root> <retain> [args...]", code=2)
    mode = argv[0]
    downloads_dir = pathlib.Path(argv[1]).resolve()
    stage_root = pathlib.Path(argv[2]).resolve()
    retain = int(argv[3])
    extra_args = argv[4:]

    if mode == "install":
        run_install(
            downloads_dir,
            stage_root,
            retain,
            extra_args,
            invoking_creds=resolve_invoking_credentials(),
        )
    elif mode == "activate":
        run_activate(downloads_dir, stage_root, extra_args)
    else:
        fail(f"Unknown command: {mode}", code=2)


if __name__ == "__main__":
    main(sys.argv[1:])
PY
