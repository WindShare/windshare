#!/usr/bin/env bash
set -euo pipefail

artifact=${1:?artifact path required}
expected=${2:?SHA-256 required}
revision=${3:?40-character commit required}
[[ $expected =~ ^[0-9a-f]{64}$ && $revision =~ ^[0-9a-f]{40}$ ]] || exit 2
[[ $(id -u) == 0 ]] || exit 2
readonly root=/srv/windshare
readonly retain_releases=3
readonly account=windshare-network
readonly lock_dir="$root/.locks"
readonly lock_file="$lock_dir/web.lock"
readonly lock_wait_secs=30
readonly directory_lock_wait_secs=30
readonly busy_exit_code=75
install -d -m 0755 "$root" "$root/releases"
# Keep the deploy lock in a root-private directory so local non-root users
# cannot pre-create it under fs.protected_regular or hold flock(LOCK_EX) via O_RDONLY.
if [[ -L "$lock_dir" ]]; then
    echo "windshare-install-web: lock directory must not be a symlink: $lock_dir" >&2
    exit 1
fi
old_umask=$(umask)
umask 077
mkdir -p "$lock_dir"
chmod 0700 "$lock_dir"
if [[ -L "$lock_file" ]]; then
    umask "$old_umask"
    echo "windshare-install-web: lock file must not be a symlink: $lock_file" >&2
    exit 1
fi
exec 9>>"$lock_file"
umask "$old_umask"
chmod 0600 "$lock_file"
if ! flock -w "$lock_wait_secs" 9; then
    printf 'event=web_release_lock_busy lock=%s wait_secs=%s\n' "$lock_file" "$lock_wait_secs" >&2
    exit "$busy_exit_code"
fi
candidate=""
link=""
trap 'rm -rf -- ${candidate:+"$candidate"} ${link:+"$link"}' EXIT
candidate=$(mktemp -d "$root/releases/.stage.XXXXXXXX")

# Ingest the unprivileged tarball through a pinned dir_fd + O_NOFOLLOW|O_NONBLOCK + fstat(S_ISREG)
# into a root-owned unlinked temp file while computing SHA-256, then extract only the verified copy.
python3 - "$artifact" "$expected" "$candidate" <<'PY'
import errno
import hashlib
import os
import pathlib
import stat
import sys
import tarfile
import tempfile
import zlib

COPY_CHUNK_BYTES = 1024 * 1024
MAX_ARCHIVE_BYTES = 64 * 1024 * 1024
MAX_EXTRACTED_BYTES = 256 * 1024 * 1024
MAX_ARCHIVE_MEMBERS = 4096
O_CLOEXEC = getattr(os, "O_CLOEXEC", 0)


def fail(message: str, code: int = 1) -> None:
    print(f"windshare-install-web: {message}", file=sys.stderr)
    raise SystemExit(code)


def open_directory_no_follow(path: pathlib.Path, label: str, *, error_code: int = 2) -> int:
    # Pin the parent directory FD without following a leaf symlink or blocking on a swapped FIFO.
    flags = os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW | os.O_NONBLOCK | O_CLOEXEC
    try:
        return os.open(path, flags)
    except OSError as exc:
        if exc.errno in (errno.ELOOP, errno.ENOTDIR):
            fail(f"{label} must be a non-symlink directory: {path}", code=error_code)
        if exc.errno == errno.ENOENT:
            fail(f"{label} not found: {path}", code=error_code)
        fail(f"Cannot open {label} {path}: {exc.strerror or exc}", code=error_code)


def open_regular_stream_in_dir(dir_fd: int, filename: str, label: str, *, error_code: int = 2):
    # Open relative to dir_fd without following symlinks or blocking on FIFOs/devices, then fstat.
    flags = os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK | O_CLOEXEC
    try:
        fd = os.open(filename, flags, dir_fd=dir_fd)
    except OSError as exc:
        if exc.errno == errno.ELOOP:
            fail(f"{label} must not be a symlink: {filename}", code=error_code)
        if exc.errno == errno.ENOENT:
            fail(f"{label} not found: {filename}", code=error_code)
        fail(f"Cannot open {label} {filename}: {exc.strerror or exc}", code=error_code)
    try:
        st = os.fstat(fd)
        if not stat.S_ISREG(st.st_mode):
            fail(f"Expected regular file for {label}: {filename}", code=error_code)
        return os.fdopen(fd, "rb")
    except BaseException:
        os.close(fd)
        raise


def stage_and_verify_archive(artifact_arg: str, expected_sha: str, staged_archive) -> None:
    if not artifact_arg or artifact_arg.endswith("/"):
        fail("Artifact path must reference a regular file", code=2)
    artifact_path = pathlib.Path(artifact_arg)
    filename = artifact_path.name
    if not filename or filename in (".", ".."):
        fail("Artifact path must reference a regular file", code=2)

    dir_fd = open_directory_no_follow(artifact_path.parent, "Artifact directory", error_code=2)
    try:
        with open_regular_stream_in_dir(dir_fd, filename, "Web artifact", error_code=2) as reader:
            if os.fstat(reader.fileno()).st_size > MAX_ARCHIVE_BYTES:
                fail(f"Web artifact exceeds maximum size ({MAX_ARCHIVE_BYTES} bytes)")
            digest = hashlib.sha256()
            copied = 0
            while True:
                remaining = MAX_ARCHIVE_BYTES - copied
                chunk = reader.read(min(COPY_CHUNK_BYTES, remaining + 1))
                if not chunk:
                    break
                copied += len(chunk)
                if copied > MAX_ARCHIVE_BYTES:
                    fail(f"Web artifact exceeds maximum size ({MAX_ARCHIVE_BYTES} bytes)")
                digest.update(chunk)
                staged_archive.write(chunk)
    finally:
        os.close(dir_fd)

    if digest.hexdigest() != expected_sha:
        fail("Web artifact checksum mismatch")


def extract_verified_archive(staged_archive, candidate_dir: pathlib.Path) -> None:
    staged_archive.seek(0)
    try:
        with tarfile.open(fileobj=staged_archive, mode="r:gz") as archive:
            members: list[tarfile.TarInfo] = []
            extracted_bytes = 0
            for member in archive:
                if len(members) >= MAX_ARCHIVE_MEMBERS:
                    fail(f"Web artifact exceeds maximum member count ({MAX_ARCHIVE_MEMBERS})")
                path = pathlib.PurePosixPath(member.name)
                if path.is_absolute() or ".." in path.parts or not (member.isfile() or member.isdir()):
                    fail("Unsafe web artifact")
                if not path.parts or path.parts[0] != "web":
                    fail("Unexpected artifact root")
                if member.size < 0:
                    fail("Unsafe web artifact")
                extracted_bytes += member.size
                if extracted_bytes > MAX_EXTRACTED_BYTES:
                    fail(f"Web artifact exceeds maximum extracted size ({MAX_EXTRACTED_BYTES} bytes)")
                members.append(member)
            archive.extractall(candidate_dir, members=members, filter="data")
    except (tarfile.TarError, zlib.error, EOFError, OSError) as exc:
        fail(f"Invalid web artifact archive: {exc}")


def main(argv: list[str]) -> None:
    if len(argv) != 3:
        fail("Expected <artifact> <expected_sha256> <candidate_dir>", code=2)
    artifact_arg, expected_sha, candidate_arg = argv
    candidate_dir = pathlib.Path(candidate_arg)
    # Keep the copied tarball unlinked under the root-owned releases parent so extraction reads
    # only the verified copy and SIGKILL cannot leave an orphaned tarball behind.
    with tempfile.TemporaryFile(dir=candidate_dir.parent, prefix=".artifact.") as staged_archive:
        stage_and_verify_archive(artifact_arg, expected_sha, staged_archive)
        extract_verified_archive(staged_archive, candidate_dir)


if __name__ == "__main__":
    main(sys.argv[1:])
PY
# Unprovisioned builds deliberately omit the signed directory; ingress returns 503.
# Release CI verifies directory trust before publishing a provisioned network.
[[ -f $candidate/web/index.html ]] || exit 1
chmod -R a+rX "$candidate"
destination="$root/releases/$revision-$expected"
if [[ ! -d $destination ]]; then mv -- "$candidate" "$destination"; fi
touch -- "$destination"

# Serialize the release switch with the timer, which may still be reading the old current.
if [[ -L "$root/directory" ]]; then
    echo 'Directory mirror path must not be a symlink' >&2
    exit 1
fi
if [[ -d "$root/directory" ]]; then
    exec 8<"$root/directory"
    if ! flock -w "$directory_lock_wait_secs" 8; then
        printf 'event=web_directory_lock_busy lock=%s wait_secs=%s\n' "$root/directory" "$directory_lock_wait_secs" >&2
        exit "$busy_exit_code"
    fi
    # Drop root privileges and close both host lock FDs before touching service-owned mirror state.
    runuser -u "$account" -- /opt/windshare-network/network-sign mirror --local-only \
        --bundle "$destination/web/.well-known/windshare-network" \
        --out "$root/directory/windshare-network.json" 8<&- 9>&-
fi
link="$root/.current.$$"
ln -s -- "$destination" "$link"
mv -Tf -- "$link" "$root/current"
exec 8<&-

pruned=$(python3 - "$root/releases" "$destination" "$retain_releases" <<'PY'
import pathlib, re, shutil, sys

RELEASE_DIR_PATTERN = re.compile(r"^[0-9a-f]{40}-[0-9a-f]{64}$")

releases_dir = pathlib.Path(sys.argv[1]).resolve()
active = pathlib.Path(sys.argv[2]).resolve()
retain = int(sys.argv[3])

older = [
    entry
    for entry in releases_dir.iterdir()
    if not entry.is_symlink()
    and entry.is_dir()
    and RELEASE_DIR_PATTERN.match(entry.name)
    and entry.resolve() != active
]
older.sort(key=lambda entry: entry.stat().st_mtime_ns, reverse=True)
keep_count = max(retain - 1, 0)
removed_releases = 0
for stale in older[keep_count:]:
    shutil.rmtree(stale)
    removed_releases += 1

print(removed_releases)
PY
)
printf 'event=web_release_installed revision=%s sha256=%s pruned=%s\n' \
    "$revision" "$expected" "$pruned"
