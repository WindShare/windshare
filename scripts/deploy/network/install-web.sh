#!/usr/bin/env bash
set -euo pipefail
# Leave the sudo-inherited cwd immediately; all script paths are absolute and the archive comes from stdin.
cd /

if (( $# != 2 )); then
    echo 'windshare-install-web: expected <40-char revision> <64-char sha256>, with the archive on stdin' >&2
    exit 2
fi
revision=$1
expected=$2
[[ $revision =~ ^[0-9a-f]{40}$ && $expected =~ ^[0-9a-f]{64}$ ]] || {
    echo 'windshare-install-web: expected <40-char revision> <64-char sha256>, with the archive on stdin' >&2
    exit 2
}
[[ $(id -u) == 0 ]] || { echo 'windshare-install-web: root privileges required' >&2; exit 2; }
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

# Stream the caller-opened archive from stdin (preserved on FD 3 across the heredoc)
# into a root-owned unlinked temp file while computing SHA-256 so root never opens caller paths.
exec 3<&0
# Run Python in isolated mode (-I) so cwd, PYTHON* env vars, and user site-packages cannot hijack stdlib imports.
python3 -I - 3 "$expected" "$candidate" <<'PY'
import gzip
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
MAX_ARCHIVE_METADATA_BYTES = 8 * 1024 * 1024
# Keep tar-stream framing headroom (headers, 512-byte alignment, EOF blocks) separate from
# MAX_EXTRACTED_BYTES while bounding gzip expansion before tarfile parses any headers.
TAR_FRAMING_HEADROOM_BYTES = 16 * 1024 * 1024
MAX_DECOMPRESSED_BYTES = MAX_EXTRACTED_BYTES + TAR_FRAMING_HEADROOM_BYTES


class ArchiveMetadataLimitError(Exception):
    pass


class BoundedTarMetadataReader:
    """Cap bytes tarfile can read during Pass 1 header scanning before extraction."""

    def __init__(self, raw_file, max_metadata_bytes: int) -> None:
        self._raw = raw_file
        self._limit = max_metadata_bytes
        self._remaining: int | None = max_metadata_bytes

    def disable_limit(self) -> None:
        self._remaining = None

    def read(self, size: int = -1) -> bytes:
        if self._remaining is not None and (size < 0 or size > self._remaining):
            raise ArchiveMetadataLimitError(
                f"Web artifact exceeds maximum metadata size ({self._limit} bytes)"
            )
        data = self._raw.read(size)
        if self._remaining is not None:
            self._remaining -= len(data)
        return data

    def seek(self, offset: int, whence: int = os.SEEK_SET) -> int:
        return self._raw.seek(offset, whence)

    def tell(self) -> int:
        return self._raw.tell()

    def __getattr__(self, name: str):
        return getattr(self._raw, name)


def fail(message: str, code: int = 1) -> None:
    print(f"windshare-install-web: {message}", file=sys.stderr)
    raise SystemExit(code)


def stage_and_verify_stream(archive_fd: int, expected_sha: str, staged_archive) -> None:
    if os.isatty(archive_fd):
        fail("Web artifact must be streamed on stdin, not a terminal", code=2)
    try:
        st = os.fstat(archive_fd)
    except OSError as exc:
        fail(f"Cannot inspect archive stream: {exc.strerror or exc}", code=2)
    if stat.S_ISDIR(st.st_mode):
        fail("Web artifact stream must not be a directory", code=2)
    if stat.S_ISREG(st.st_mode) and st.st_size > MAX_ARCHIVE_BYTES:
        fail(f"Web artifact exceeds maximum size ({MAX_ARCHIVE_BYTES} bytes)")

    digest = hashlib.sha256()
    copied = 0
    try:
        reader = os.fdopen(archive_fd, "rb", closefd=False)
    except OSError as exc:
        fail(f"Cannot open archive stream: {exc.strerror or exc}", code=2)
    with reader:
        while True:
            remaining = MAX_ARCHIVE_BYTES - copied
            try:
                chunk = reader.read(min(COPY_CHUNK_BYTES, remaining + 1))
            except OSError as exc:
                fail(f"Cannot read archive stream: {exc.strerror or exc}")
            if not chunk:
                break
            copied += len(chunk)
            if copied > MAX_ARCHIVE_BYTES:
                fail(f"Web artifact exceeds maximum size ({MAX_ARCHIVE_BYTES} bytes)")
            digest.update(chunk)
            staged_archive.write(chunk)

    if digest.hexdigest() != expected_sha:
        fail("Web artifact checksum mismatch")


def decompress_verified_archive(staged_archive, decompressed_tar) -> None:
    staged_archive.seek(0)
    decompressed = 0
    try:
        with gzip.GzipFile(fileobj=staged_archive, mode="rb") as reader:
            while True:
                remaining = MAX_DECOMPRESSED_BYTES - decompressed
                chunk = reader.read(min(COPY_CHUNK_BYTES, remaining + 1))
                if not chunk:
                    break
                decompressed += len(chunk)
                if decompressed > MAX_DECOMPRESSED_BYTES:
                    fail(f"Web artifact exceeds maximum decompressed size ({MAX_DECOMPRESSED_BYTES} bytes)")
                decompressed_tar.write(chunk)
    except (zlib.error, EOFError, OSError) as exc:
        fail(f"Invalid web artifact archive: {exc}")


def extract_verified_tar(decompressed_tar, candidate_dir: pathlib.Path) -> None:
    decompressed_tar.seek(0)
    bounded_reader = BoundedTarMetadataReader(decompressed_tar, MAX_ARCHIVE_METADATA_BYTES)
    try:
        with tarfile.open(fileobj=bounded_reader, mode="r:") as archive:
            members: list[tarfile.TarInfo] = []
            extracted_bytes = 0
            for member in archive:
                if len(members) >= MAX_ARCHIVE_MEMBERS:
                    fail(f"Web artifact exceeds maximum member count ({MAX_ARCHIVE_MEMBERS})")
                path = pathlib.PurePosixPath(member.name)
                if (
                    path.is_absolute()
                    or ".." in path.parts
                    or member.issparse()
                    or member.type not in (tarfile.REGTYPE, tarfile.AREGTYPE, tarfile.DIRTYPE)
                ):
                    fail("Unsafe web artifact")
                if not path.parts or path.parts[0] != "web":
                    fail("Unexpected artifact root")
                if member.size < 0:
                    fail("Unsafe web artifact")
                extracted_bytes += member.size
                if extracted_bytes > MAX_EXTRACTED_BYTES:
                    fail(f"Web artifact exceeds maximum extracted size ({MAX_EXTRACTED_BYTES} bytes)")
                members.append(member)
            # Header scanning is complete and member sizes are bounded; allow extractall
            # to stream validated file payloads via direct seek without re-decompressing gzip.
            bounded_reader.disable_limit()
            archive.extractall(candidate_dir, members=members, filter="data")
    except ArchiveMetadataLimitError as exc:
        fail(str(exc))
    except (tarfile.TarError, EOFError, OSError) as exc:
        fail(f"Invalid web artifact archive: {exc}")


def main(argv: list[str]) -> None:
    if len(argv) != 3:
        fail("Expected <archive_fd> <expected_sha256> <candidate_dir>", code=2)
    archive_fd_arg, expected_sha, candidate_arg = argv
    try:
        archive_fd = int(archive_fd_arg)
    except ValueError:
        fail(f"Invalid archive descriptor: {archive_fd_arg}", code=2)
    if archive_fd < 0:
        fail(f"Invalid archive descriptor: {archive_fd_arg}", code=2)
    candidate_dir = pathlib.Path(candidate_arg)
    # Keep intermediate archives unlinked under the root-owned releases parent so SIGKILL
    # cannot leave orphans behind, and close the compressed copy before extraction so disk
    # usage stays bounded to one uncompressed tar stream plus extracted files.
    with tempfile.TemporaryFile(dir=candidate_dir.parent, prefix=".tar.") as decompressed_tar:
        with tempfile.TemporaryFile(dir=candidate_dir.parent, prefix=".artifact.") as staged_archive:
            stage_and_verify_stream(archive_fd, expected_sha, staged_archive)
            decompress_verified_archive(staged_archive, decompressed_tar)
        extract_verified_tar(decompressed_tar, candidate_dir)


if __name__ == "__main__":
    main(sys.argv[1:])
PY
exec 3<&-
# Unprovisioned builds deliberately omit the signed directory; ingress returns 503.
# Release CI verifies directory trust before publishing a provisioned network.
[[ -f $candidate/web/index.html ]] || exit 1
chmod -R a+rX "$candidate"
destination="$root/releases/$revision-$expected"
if [[ -L $destination || ( -e $destination && ! -d $destination ) ]]; then
    echo "windshare-install-web: release path must be a non-symlink directory: $destination" >&2
    exit 1
fi

# A rollback also replaces get-wind.sh. Serialize only legacy switches with
# mirror activation so the checked catalog cannot change before current moves.
frontend=$candidate
if [[ -d $destination ]]; then frontend=$destination; fi
if [[ -f $frontend/web/release-layout ]]; then
    [[ $(<"$frontend/web/release-layout") == windshare-cli ]] || {
        printf 'event=web_layout_unknown revision=%s\n' "$revision" >&2
        exit 1
    }
else
    [[ ! -L $lock_dir/downloads.lock ]] || { echo 'Invalid downloads lock' >&2; exit 1; }
    umask 077
    exec 7>>"$lock_dir/downloads.lock"
    umask "$old_umask"
    if ! flock -w "$lock_wait_secs" 7; then
        printf 'event=web_downloads_lock_busy revision=%s\n' "$revision" >&2
        exit "$busy_exit_code"
    fi
    if [[ -f $root/downloads/latest ]]; then
        version=$(<"$root/downloads/latest")
        [[ $version =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]] || { echo 'Invalid downloads/latest' >&2; exit 1; }
        # Older mirror installers could omit the CLI from manifest.json.
        while read -r _ filename || [[ -n ${filename:-} ]]; do
            if [[ ${filename#\*} == "windshare-cli-$version-"* ]]; then
                printf 'event=web_layout_incompatible revision=%s mirror=%s\n' "$revision" "$version" >&2
                echo 'Activate a pre-rename mirror before rolling back this frontend.' >&2
                exit 1
            fi
        done < "$root/downloads/$version/SHA256SUMS"
    fi
fi

# Validate and reconcile the mirror against $candidate before promoting into releases/
# so lock contention or mirror rejection cannot leave an unactivated release directory
# with the newest mtime to displace healthy rollback targets during pruning.
# Hold FD 8 across promotion and the current switch to serialize with the directory timer.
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
    # The service account must never inherit a host deploy lock.
    runuser -u "$account" -- /opt/windshare-network/network-sign mirror --local-only \
        --bundle "$candidate/web/.well-known/windshare-network" \
        --out "$root/directory/windshare-network.json" 7>&- 8<&- 9>&-
fi
if [[ ! -d $destination ]]; then mv -T -- "$candidate" "$destination"; fi
touch -- "$destination"
link="$root/.current.$$"
ln -s -- "$destination" "$link"
mv -Tf -- "$link" "$root/current"
exec 7>&-
exec 8<&-

pruned=$(python3 -I - "$root/releases" "$destination" "$retain_releases" <<'PY'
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
