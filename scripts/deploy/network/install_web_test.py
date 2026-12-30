import contextlib
import gzip
import hashlib
import io
import os
from pathlib import Path
import re
import shlex
import shutil
import stat
import subprocess
import sys
import sysconfig
import tarfile
import tempfile
import unittest
from unittest import mock

if os.name == "posix":
    import fcntl
else:
    fcntl = None


INSTALL_SCRIPT = Path(__file__).resolve().with_name("install-web.sh")
HEREDOC_PATTERN = re.compile(r"<<'PY'\r?\n(.*?)\r?\nPY(?:\r?\n|$)", re.DOTALL)


def load_embedded_python_blocks() -> tuple[str, str]:
    blocks = HEREDOC_PATTERN.findall(INSTALL_SCRIPT.read_text(encoding="utf-8"))
    if len(blocks) != 2:
        raise AssertionError(f"Expected 2 embedded Python blocks in install-web.sh, found {len(blocks)}")
    return blocks[0], blocks[1]


EXTRACT_BLOCK, PRUNE_BLOCK = load_embedded_python_blocks()


def run_block(
    code: str,
    *args: str,
    input_bytes: bytes | None = None,
    stdin_file=None,
) -> subprocess.CompletedProcess[bytes]:
    kwargs: dict[str, object] = {
        "check": False,
        "capture_output": True,
        "timeout": 10,
    }
    if input_bytes is not None:
        kwargs["input"] = input_bytes
    elif stdin_file is not None:
        kwargs["stdin"] = stdin_file
    return subprocess.run([sys.executable, "-c", code, *args], **kwargs)


def load_extract_namespace() -> dict[str, object]:
    namespace: dict[str, object] = {"__name__": "windshare_install_web_test"}
    exec(compile(EXTRACT_BLOCK, str(INSTALL_SCRIPT), "exec"), namespace)
    return namespace


def make_archive(path: Path, entries: dict[str, bytes], *, tar_format: int = tarfile.DEFAULT_FORMAT) -> str:
    with tarfile.open(path, "w:gz", format=tar_format) as archive:
        for name, data in entries.items():
            info = tarfile.TarInfo(name)
            info.size = len(data)
            archive.addfile(info, io.BytesIO(data))
    return hashlib.sha256(path.read_bytes()).hexdigest()


def pad_tar_block(data: bytes) -> bytes:
    remainder = len(data) % tarfile.BLOCKSIZE
    return data if remainder == 0 else data + (b"\x00" * (tarfile.BLOCKSIZE - remainder))


def encode_pax_record(key: str, value: str) -> bytes:
    body = f" {key}={value}\n".encode("utf-8")
    length = len(body) + 1
    while len(str(length)) + len(body) != length:
        length = len(str(length)) + len(body)
    return f"{length}".encode("ascii") + body


def write_gzipped_tar(path: Path, raw_tar: bytes) -> str:
    compressed = gzip.compress(raw_tar, compresslevel=9)
    path.write_bytes(compressed)
    return hashlib.sha256(compressed).hexdigest()


def build_header_bomb_tar(header_type: bytes, payload: bytes, *, declared_size: int | None = None) -> bytes:
    header_name = (
        "PaxHeaders/bomb"
        if header_type in (tarfile.XHDTYPE, tarfile.XGLTYPE)
        else "././@LongLink"
    )
    hdr = tarfile.TarInfo(header_name)
    hdr.type = header_type
    hdr.size = len(payload) if declared_size is None else declared_size
    member = tarfile.TarInfo("web/index.html")
    member.size = 4
    return (
        hdr.tobuf(tarfile.GNU_FORMAT)
        + pad_tar_block(payload)
        + member.tobuf(tarfile.GNU_FORMAT)
        + pad_tar_block(b"html")
        + (b"\x00" * (2 * tarfile.BLOCKSIZE))
    )


def build_pax_sparse_tar() -> bytes:
    pax_payload = b"".join(
        [
            encode_pax_record("GNU.sparse.major", "1"),
            encode_pax_record("GNU.sparse.minor", "0"),
            encode_pax_record("GNU.sparse.name", "web/sparse.bin"),
            encode_pax_record("GNU.sparse.realsize", "4096"),
        ]
    )
    pax_hdr = tarfile.TarInfo("PaxHeaders/sparse")
    pax_hdr.type = tarfile.XHDTYPE
    pax_hdr.size = len(pax_payload)

    sparse_map = pad_tar_block(b"1\n0\n0\n")
    member = tarfile.TarInfo("web/GNUSparseFile.0/sparse.bin")
    member.type = tarfile.REGTYPE
    member.size = len(sparse_map)
    return (
        pax_hdr.tobuf(tarfile.GNU_FORMAT)
        + pad_tar_block(pax_payload)
        + member.tobuf(tarfile.GNU_FORMAT)
        + sparse_map
        + (b"\x00" * (2 * tarfile.BLOCKSIZE))
    )


def build_gnu_sparse_tar() -> bytes:
    member = tarfile.TarInfo("web/sparse-gnu.bin")
    member.type = tarfile.GNUTYPE_SPARSE
    member.size = 0
    raw = bytearray(member.tobuf(tarfile.GNU_FORMAT))
    # Populate GNU sparse realsize (offset 483..495) and recompute header checksum.
    raw[483:495] = f"{4096:011o}\x00".encode("ascii")
    raw[148:156] = b"        "
    checksum = sum(raw)
    raw[148:156] = f"{checksum:06o}\x00 ".encode("ascii")
    return bytes(raw) + (b"\x00" * (2 * tarfile.BLOCKSIZE))


def release_dirname(tag_index: int, sha256: str) -> str:
    return f"{tag_index:040x}-{sha256}"


@unittest.skipUnless(os.name == "posix", "Host installer targets Linux/POSIX fd APIs")
class InstallWebTests(unittest.TestCase):
    def _install_release(
        self,
        root: Path,
        *,
        tag_index: int,
        retain: int = 3,
        mtime_ns: int,
    ) -> tuple[Path, int]:
        releases = root / "releases"
        releases.mkdir(exist_ok=True)

        entries: dict[str, bytes] = {
            "web/index.html": f"<html>{tag_index}</html>".encode(),
            "web/get-wind.sh": b"#!/usr/bin/env sh\n",
        }
        archive_path = root / f"artifact-{tag_index}.tar.gz"
        digest = make_archive(archive_path, entries)
        candidate = releases / f".stage-{tag_index}"
        candidate.mkdir()

        extracted = run_block(EXTRACT_BLOCK, "0", digest, str(candidate), input_bytes=archive_path.read_bytes())
        self.assertEqual(extracted.returncode, 0, extracted.stderr.decode("utf-8", errors="replace"))

        destination = releases / release_dirname(tag_index, digest)
        if not destination.exists():
            candidate.rename(destination)
        os.utime(destination, ns=(mtime_ns, mtime_ns))

        pruned = run_block(PRUNE_BLOCK, str(releases), str(destination), str(retain))
        self.assertEqual(pruned.returncode, 0, pruned.stderr.decode("utf-8", errors="replace"))
        return destination, int(pruned.stdout.decode("utf-8").strip())

    def test_prunes_stale_web_releases_without_touching_downloads_mirror(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            downloads = root / "downloads"
            (downloads / "v0.1.3").mkdir(parents=True)
            (downloads / "v0.1.3/windshare-cli-v0.1.3-linux-x64.tar.gz").write_bytes(b"binary")
            (downloads / "latest").write_text("v0.1.3\n", encoding="utf-8")

            r1, p1 = self._install_release(root, tag_index=1, mtime_ns=1_000_000_000)
            r2, p2 = self._install_release(root, tag_index=2, mtime_ns=2_000_000_000)
            r3, p3 = self._install_release(root, tag_index=3, mtime_ns=3_000_000_000)
            r4, p4 = self._install_release(root, tag_index=4, mtime_ns=4_000_000_000)

            self.assertEqual((p1, p2, p3, p4), (0, 0, 0, 1))
            self.assertFalse(r1.exists())
            self.assertTrue(r2.is_dir() and r3.is_dir() and r4.is_dir())
            self.assertEqual(list((root / "releases").glob(".artifact.*")), [])
            self.assertEqual(list((root / "releases").glob(".tar.*")), [])
            # Independent regional downloads remain completely untouched by web deploys.
            self.assertEqual((downloads / "latest").read_text(encoding="utf-8"), "v0.1.3\n")
            self.assertEqual(
                (downloads / "v0.1.3/windshare-cli-v0.1.3-linux-x64.tar.gz").read_bytes(),
                b"binary",
            )

    def test_rejects_downloads_root_and_path_traversal_entries(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            for label, entries, expected_err in [
                (
                    "downloads-root",
                    {"web/index.html": b"<html/>", "downloads/v0.1.8/pkg.tar.gz": b"bad"},
                    "Unexpected artifact root",
                ),
                (
                    "traversal",
                    {"web/../escape.txt": b"bad"},
                    "Unsafe web artifact",
                ),
            ]:
                archive_path = root / f"{label}.tar.gz"
                digest = make_archive(archive_path, entries)
                candidate = root / f"stage-{label}"
                candidate.mkdir()
                result = run_block(EXTRACT_BLOCK, "0", digest, str(candidate), input_bytes=archive_path.read_bytes())
                self.assertNotEqual(result.returncode, 0, label)
                self.assertIn(expected_err, result.stderr.decode("utf-8", errors="replace"))

    def test_rejects_checksum_mismatch_directory_tty_and_invalid_descriptors(self):
        import pty

        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            real_archive = root / "real.tar.gz"
            real_digest = make_archive(real_archive, {"web/index.html": b"<html/>"})
            real_bytes = real_archive.read_bytes()

            # Checksum mismatch must fail before extracting anything.
            stage_bad_sha = root / "stage-bad-sha"
            stage_bad_sha.mkdir()
            res_bad_sha = run_block(EXTRACT_BLOCK, "0", "0" * 64, str(stage_bad_sha), input_bytes=real_bytes)
            self.assertEqual(res_bad_sha.returncode, 1)
            self.assertIn("Web artifact checksum mismatch", res_bad_sha.stderr.decode("utf-8", errors="replace"))
            self.assertEqual(list(stage_bad_sha.iterdir()), [])

            # Directory FD passed as archive stream (as on FD 3 in install-web.sh) must be rejected.
            real_dir = root / "real-dir"
            real_dir.mkdir()
            stage_dir = root / "stage-dir"
            stage_dir.mkdir()
            dir_fd = os.open(real_dir, os.O_RDONLY | os.O_DIRECTORY)
            try:
                res_dir = subprocess.run(
                    [sys.executable, "-c", EXTRACT_BLOCK, str(dir_fd), real_digest, str(stage_dir)],
                    input=b"",
                    pass_fds=(dir_fd,),
                    check=False,
                    capture_output=True,
                    timeout=10,
                )
            finally:
                os.close(dir_fd)
            self.assertEqual(res_dir.returncode, 2)
            self.assertIn("must not be a directory", res_dir.stderr.decode("utf-8", errors="replace"))

            # Interactive TTY on stdin must fail fast instead of hanging waiting for EOF.
            master_fd, slave_fd = pty.openpty()
            try:
                stage_tty = root / "stage-tty"
                stage_tty.mkdir()
                res_tty = run_block(EXTRACT_BLOCK, "0", real_digest, str(stage_tty), stdin_file=slave_fd)
            finally:
                os.close(slave_fd)
                os.close(master_fd)
            self.assertEqual(res_tty.returncode, 2)
            self.assertIn("not a terminal", res_tty.stderr.decode("utf-8", errors="replace"))

            # Invalid archive FD values fail cleanly with exit code 2.
            stage_bad_fd = root / "stage-bad-fd"
            stage_bad_fd.mkdir()
            res_bad_fd = run_block(EXTRACT_BLOCK, "-1", real_digest, str(stage_bad_fd), input_bytes=b"")
            self.assertEqual(res_bad_fd.returncode, 2)
            self.assertIn("Invalid archive descriptor", res_bad_fd.stderr.decode("utf-8", errors="replace"))

            self.assertEqual(list(root.glob(".artifact.*")), [])
            self.assertEqual(list(root.glob(".tar.*")), [])

    def test_enforces_archive_size_extracted_size_and_member_limits(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            # Production MAX_ARCHIVE_BYTES cap rejects an oversized redirected sparse file without copying it.
            sparse_archive = root / "sparse.tar.gz"
            with sparse_archive.open("wb") as handle:
                handle.truncate(64 * 1024 * 1024 + 1)
            stage_sparse = root / "stage-sparse"
            stage_sparse.mkdir()
            with sparse_archive.open("rb") as handle:
                res_sparse = run_block(EXTRACT_BLOCK, "0", "0" * 64, str(stage_sparse), stdin_file=handle)
            self.assertEqual(res_sparse.returncode, 1)
            self.assertIn("exceeds maximum size", res_sparse.stderr.decode("utf-8", errors="replace"))

            # Streaming pipe enforces MAX_ARCHIVE_BYTES even when fstat(pipe).st_size is 0.
            ns = load_extract_namespace()
            ns["MAX_ARCHIVE_BYTES"] = 32
            read_fd, write_fd = os.pipe()
            try:
                os.write(write_fd, b"x" * 64)
                os.close(write_fd)
                write_fd = -1
                stage_pipe = root / "stage-pipe"
                stage_pipe.mkdir()
                pipe_err = io.StringIO()
                with contextlib.redirect_stderr(pipe_err), self.assertRaises(SystemExit) as pipe_exc:
                    ns["main"]([str(read_fd), "0" * 64, str(stage_pipe)])
                self.assertEqual(pipe_exc.exception.code, 1)
                self.assertIn("exceeds maximum size", pipe_err.getvalue())
            finally:
                os.close(read_fd)
                if write_fd >= 0:
                    os.close(write_fd)

            # Extracted byte cap rejects a highly compressible payload (gzip bomb defense).
            ns = load_extract_namespace()
            ns["MAX_EXTRACTED_BYTES"] = 1024
            bomb_archive = root / "bomb.tar.gz"
            bomb_digest = make_archive(bomb_archive, {"web/index.html": b"\x00" * 4096})
            stage_bomb = root / "stage-bomb"
            stage_bomb.mkdir()
            bomb_fd = os.open(bomb_archive, os.O_RDONLY)
            try:
                bomb_err = io.StringIO()
                with contextlib.redirect_stderr(bomb_err), self.assertRaises(SystemExit) as bomb_exc:
                    ns["main"]([str(bomb_fd), bomb_digest, str(stage_bomb)])
                self.assertEqual(bomb_exc.exception.code, 1)
                self.assertIn("exceeds maximum extracted size", bomb_err.getvalue())
                self.assertEqual(list(stage_bomb.iterdir()), [])
            finally:
                os.close(bomb_fd)

            # Member count cap rejects archives with too many entries.
            ns = load_extract_namespace()
            ns["MAX_ARCHIVE_MEMBERS"] = 2
            many_archive = root / "many.tar.gz"
            many_digest = make_archive(
                many_archive,
                {
                    "web/index.html": b"1",
                    "web/a.js": b"2",
                    "web/b.js": b"3",
                },
            )
            stage_many = root / "stage-many"
            stage_many.mkdir()
            many_fd = os.open(many_archive, os.O_RDONLY)
            try:
                many_err = io.StringIO()
                with contextlib.redirect_stderr(many_err), self.assertRaises(SystemExit) as many_exc:
                    ns["main"]([str(many_fd), many_digest, str(stage_many)])
                self.assertEqual(many_exc.exception.code, 1)
                self.assertIn("exceeds maximum member count", many_err.getvalue())
                self.assertEqual(list(stage_many.iterdir()), [])
            finally:
                os.close(many_fd)

    def test_bounds_decompressed_stream_metadata_headers_sparse_files_and_decompresses_once(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)

            def run_extract(ns: dict[str, object], archive_path: Path, digest: str, stage: Path) -> tuple[int, str]:
                fd = os.open(archive_path, os.O_RDONLY)
                try:
                    stderr_buf = io.StringIO()
                    with contextlib.redirect_stderr(stderr_buf):
                        try:
                            ns["main"]([str(fd), digest, str(stage)])
                        except SystemExit as exc:
                            return int(exc.code or 0), stderr_buf.getvalue()
                    return 0, stderr_buf.getvalue()
                finally:
                    os.close(fd)

            # Decompressed stream cap stops a PAX header gzip bomb before tarfile parses any headers.
            pax_gzip_bomb = root / "pax-gzip-bomb.tar.gz"
            pax_gzip_digest = write_gzipped_tar(
                pax_gzip_bomb,
                build_header_bomb_tar(tarfile.XHDTYPE, b"5 a=\n" * 20_000),
            )
            ns = load_extract_namespace()
            ns["MAX_DECOMPRESSED_BYTES"] = 32 * 1024
            tar_opened = False

            def fail_if_tar_opened(*args, **kwargs):
                nonlocal tar_opened
                tar_opened = True
                raise AssertionError("tarfile.open must not run when decompression exceeds MAX_DECOMPRESSED_BYTES")

            with mock.patch.object(tarfile, "open", side_effect=fail_if_tar_opened):
                stage_gzip_bomb = root / "stage-pax-gzip-bomb"
                stage_gzip_bomb.mkdir()
                code, err = run_extract(ns, pax_gzip_bomb, pax_gzip_digest, stage_gzip_bomb)
            self.assertEqual(code, 1)
            self.assertIn("exceeds maximum decompressed size", err)
            self.assertFalse(tar_opened)
            self.assertEqual(list(stage_gzip_bomb.iterdir()), [])

            # Metadata read cap blocks PAX (x/g) and GNU longname (L) bombs — including lying
            # header sizes — even when the decompressed tar stream fits within MAX_DECOMPRESSED_BYTES.
            for label, raw_tar in [
                ("pax-extended", build_header_bomb_tar(tarfile.XHDTYPE, b"5 a=\n" * 4000)),
                ("pax-global", build_header_bomb_tar(tarfile.XGLTYPE, b"5 a=\n" * 4000)),
                ("gnu-longname", build_header_bomb_tar(tarfile.GNUTYPE_LONGNAME, b"web/" + (b"a" * 20_000) + b"\x00")),
                ("pax-lying-size", build_header_bomb_tar(tarfile.XHDTYPE, b"", declared_size=1024 * 1024 * 1024)),
            ]:
                archive_path = root / f"{label}.tar.gz"
                digest = write_gzipped_tar(archive_path, raw_tar)
                ns = load_extract_namespace()
                ns["MAX_ARCHIVE_METADATA_BYTES"] = 4 * 1024
                stage = root / f"stage-{label}"
                stage.mkdir()
                code, err = run_extract(ns, archive_path, digest, stage)
                self.assertEqual(code, 1, label)
                self.assertIn("exceeds maximum metadata size", err, label)
                self.assertEqual(list(stage.iterdir()), [], label)

            # Sparse members (PAX 1.0 and GNU sparse) are rejected even when small.
            for label, raw_tar in [
                ("pax-sparse", build_pax_sparse_tar()),
                ("gnu-sparse", build_gnu_sparse_tar()),
            ]:
                archive_path = root / f"{label}.tar.gz"
                digest = write_gzipped_tar(archive_path, raw_tar)
                ns = load_extract_namespace()
                stage = root / f"stage-{label}"
                stage.mkdir()
                code, err = run_extract(ns, archive_path, digest, stage)
                self.assertEqual(code, 1, label)
                self.assertIn("Unsafe web artifact", err, label)
                self.assertEqual(list(stage.iterdir()), [], label)

            # Non-gzip archive input fails cleanly without traceback.
            plain_tar = root / "plain.tar"
            with tarfile.open(plain_tar, "w:") as archive:
                info = tarfile.TarInfo("web/index.html")
                info.size = 4
                archive.addfile(info, io.BytesIO(b"html"))
            plain_digest = hashlib.sha256(plain_tar.read_bytes()).hexdigest()
            ns = load_extract_namespace()
            stage_plain = root / "stage-plain"
            stage_plain.mkdir()
            code, err = run_extract(ns, plain_tar, plain_digest, stage_plain)
            self.assertEqual(code, 1)
            self.assertIn("Invalid web artifact archive", err)
            self.assertEqual(list(stage_plain.iterdir()), [])

            # Legitimate PAX and GNU longname archives (>100-char paths) extract cleanly
            # and decompress the gzip stream only once without seeking/rewinding.
            long_relpath = f"web/assets/{'a' * 110}.js"
            for label, tar_format in [("pax", tarfile.PAX_FORMAT), ("gnu", tarfile.GNU_FORMAT)]:
                archive_path = root / f"valid-{label}.tar.gz"
                entries = {
                    "web/index.html": f"<html>{label}</html>".encode(),
                    long_relpath: b"console.log('ok');\n" * 512,
                }
                digest = make_archive(archive_path, entries, tar_format=tar_format)
                expected_tar_bytes = len(gzip.decompress(archive_path.read_bytes()))

                ns = load_extract_namespace()
                real_gzip_cls = gzip.GzipFile
                gzip_opens = 0
                gzip_seeks = 0
                gzip_bytes_read = 0

                class CountingGzipFile(real_gzip_cls):
                    def __init__(self, *args, **kwargs):
                        nonlocal gzip_opens
                        gzip_opens += 1
                        super().__init__(*args, **kwargs)

                    def read(self, size=-1):
                        nonlocal gzip_bytes_read
                        chunk = super().read(size)
                        gzip_bytes_read += len(chunk)
                        return chunk

                    def seek(self, offset, whence=io.SEEK_SET):
                        nonlocal gzip_seeks
                        gzip_seeks += 1
                        return super().seek(offset, whence)

                ns["gzip"] = type(sys)("counting_gzip")
                ns["gzip"].GzipFile = CountingGzipFile
                stage = root / f"stage-valid-{label}"
                stage.mkdir()
                code, err = run_extract(ns, archive_path, digest, stage)
                self.assertEqual(code, 0, err)
                self.assertEqual((stage / "web/index.html").read_bytes(), entries["web/index.html"])
                self.assertEqual((stage / long_relpath).read_bytes(), entries[long_relpath])
                self.assertEqual(gzip_opens, 1, label)
                self.assertEqual(gzip_seeks, 0, label)
                self.assertEqual(gzip_bytes_read, expected_tar_bytes, label)

            self.assertEqual(list(root.glob(".artifact.*")), [])
            self.assertEqual(list(root.glob(".tar.*")), [])

    def test_wrapper_rejects_legacy_three_arg_and_swapped_invocations(self):
        rev = "a" * 40
        sha = "b" * 64
        for args in [
            [],
            [rev],
            ["/tmp/legacy.tar.gz", sha, rev],
            [sha, rev],
        ]:
            res = subprocess.run(
                ["bash", str(INSTALL_SCRIPT), *args],
                input=b"",
                check=False,
                capture_output=True,
                timeout=10,
            )
            self.assertEqual(res.returncode, 2, args)
            self.assertIn("with the archive on stdin", res.stderr.decode("utf-8", errors="replace"))

    def _prepare_shell_installer(
        self,
        work: Path,
        root: Path,
        *,
        lock_wait_secs: int = 1,
        directory_lock_wait_secs: int = 1,
    ) -> tuple[Path, dict[str, str], Path]:
        script_text = INSTALL_SCRIPT.read_text(encoding="utf-8")
        self.assertNotIn("/run/lock/", script_text)
        self.assertIn('readonly lock_dir="$root/.locks"', script_text)
        self.assertIn("readonly lock_wait_secs=30", script_text)
        self.assertIn("readonly directory_lock_wait_secs=30", script_text)
        self.assertIn("readonly busy_exit_code=75", script_text)

        rewritten = re.sub(
            r"^readonly root=.*$",
            lambda _: f"readonly root={shlex.quote(str(root))}",
            script_text,
            count=1,
            flags=re.MULTILINE,
        )
        rewritten = re.sub(
            r"^readonly lock_wait_secs=.*$",
            f"readonly lock_wait_secs={lock_wait_secs}",
            rewritten,
            count=1,
            flags=re.MULTILINE,
        )
        rewritten = re.sub(
            r"^readonly directory_lock_wait_secs=.*$",
            f"readonly directory_lock_wait_secs={directory_lock_wait_secs}",
            rewritten,
            count=1,
            flags=re.MULTILINE,
        )
        script_copy = work / "install-web.sh"
        script_copy.write_text(rewritten, encoding="utf-8")

        mock_bin = work / "bin"
        mock_bin.mkdir(exist_ok=True)
        runuser_log = work / "runuser.log"
        id_stub = mock_bin / "id"
        id_stub.write_text("#!/usr/bin/env bash\n[[ $1 == -u ]] && echo 0\n", encoding="utf-8")
        id_stub.chmod(0o755)
        runuser_stub = mock_bin / "runuser"
        runuser_stub.write_text(
            "#!/usr/bin/env bash\n"
            "set -eu\n"
            "[[ $(pwd) == / ]]\n"
            "[[ ! -e /proc/$$/fd/3 && ! -e /proc/$$/fd/7 && ! -e /proc/$$/fd/8 && ! -e /proc/$$/fd/9 ]]\n"
            "[[ $1 == -u && $2 == windshare-network && $3 == -- ]]\n"
            "if [[ -n ${MOCK_RUNUSER_FORBID_PATH:-} && -e ${MOCK_RUNUSER_FORBID_PATH} ]]; then\n"
            '    echo "unexpected premature release dir: $MOCK_RUNUSER_FORBID_PATH" >&2\n'
            "    exit 99\n"
            "fi\n"
            "if [[ -n ${MOCK_RUNUSER_ASSERT_BUNDLE_PERMS:-} ]]; then\n"
            '    bundle="$8"\n'
            '    stage_dir="${bundle%/web/.well-known/windshare-network}"\n'
            '    [[ $(stat -c %a "$stage_dir") == 755 && $(stat -c %a "$bundle") == 644 ]]\n'
            "fi\n"
            f'printf "%s\\n" "$*" >> {shlex.quote(str(runuser_log))}\n'
            'exit "${MOCK_RUNUSER_EXIT:-0}"\n',
            encoding="utf-8",
        )
        runuser_stub.chmod(0o755)

        env = os.environ.copy()
        env["PATH"] = f"{mock_bin}:{env.get('PATH', '')}"
        return script_copy, env, runuser_log

    @unittest.skipUnless(sys.platform == "linux", "Linux deployment locks")
    def test_legacy_rollback_requires_compatible_mirror_before_switch(self):
        layout = (INSTALL_SCRIPT.parents[3] / "scripts/ci/_releaseassets/layout").read_bytes()
        with tempfile.TemporaryDirectory() as tmp:
            work = Path(tmp)
            root = work / "srv"
            script, env, _ = self._prepare_shell_installer(work, root, lock_wait_secs=0)
            downloads = root / "downloads"
            version = "v1.2.3"
            (downloads / version).mkdir(parents=True)
            (downloads / "latest").write_text(version + "\n")
            sums = downloads / version / "SHA256SUMS"
            sums.write_text(f"{'a' * 64} *windshare-cli-{version}-linux-x64.tar.gz")

            def deploy(index, entries):
                archive = work / f"{index}.tar.gz"
                digest = make_archive(archive, {"web/index.html": str(index).encode(), **entries})
                return subprocess.run(
                    ["bash", str(script), f"{index:040x}", digest], env=env,
                    input=archive.read_bytes(), capture_output=True, timeout=10,
                )

            installed = deploy(2, {"web/release-layout": layout})
            self.assertEqual(installed.returncode, 0, installed.stderr)
            active = (root / "current").readlink()
            rejected = deploy(1, {})
            self.assertNotEqual(rejected.returncode, 0)
            self.assertIn(b"event=web_layout_incompatible", rejected.stderr)
            self.assertEqual((root / "current").readlink(), active)
            self.assertEqual(list((root / "releases").iterdir()), [active])

            sums.write_text(f"{'a' * 64}  windshare-{version}-linux-amd64.tar.gz\n")
            with (root / ".locks/downloads.lock").open("r") as lock:
                fcntl.flock(lock, fcntl.LOCK_EX)
                self.assertEqual(deploy(1, {}).returncode, 75)
                self.assertEqual((root / "current").readlink(), active)
            rollback = deploy(1, {})
            self.assertEqual(rollback.returncode, 0, rollback.stderr)
            self.assertEqual((root / "current/web/index.html").read_bytes(), b"1")

    def test_shell_wrapper_enforces_private_lock_perms_inode_and_bounded_busy_exits(self):
        if sys.platform != "linux" and (shutil.which("bash") is None or shutil.which("flock") is None):
            self.skipTest("bash and flock are required for shell wrapper lock tests")

        with tempfile.TemporaryDirectory() as tmp:
            work = Path(tmp)
            root = work / "srv"
            script_copy, env, runuser_log = self._prepare_shell_installer(work, root)

            archive1 = work / "web-1.tar.gz"
            digest1 = make_archive(archive1, {"web/index.html": b"<html>v1</html>"})
            rev1 = f"{1:040x}"
            archive2 = work / "web-2.tar.gz"
            digest2 = make_archive(archive2, {"web/index.html": b"<html>v2</html>"})
            rev2 = f"{2:040x}"
            archive3 = work / "web-3.tar.gz"
            digest3 = make_archive(archive3, {"web/index.html": b"<html>v3</html>"})
            rev3 = f"{3:040x}"

            directory = root / "directory"
            directory.mkdir(parents=True)
            os.chmod(root, 0o755)
            os.chmod(directory, 0o755)

            def run_shell_install(archive_path: Path, rev: str, digest: str) -> subprocess.CompletedProcess[str]:
                with archive_path.open("rb") as archive_stdin:
                    return subprocess.run(
                        ["bash", str(script_copy), rev, digest],
                        stdin=archive_stdin,
                        env=env,
                        check=False,
                        capture_output=True,
                        text=True,
                        timeout=15,
                    )

            res1 = run_shell_install(archive1, rev1, digest1)
            self.assertEqual(res1.returncode, 0, res1.stderr)
            self.assertIn(f"event=web_release_installed revision={rev1} sha256={digest1}", res1.stdout)
            self.assertTrue(runuser_log.is_file())
            self.assertIn("network-sign mirror --local-only", runuser_log.read_text(encoding="utf-8"))

            lock_dir = root / ".locks"
            lock_file = lock_dir / "web.lock"
            self.assertEqual(stat.S_IMODE(root.stat().st_mode), 0o755)
            self.assertEqual(stat.S_IMODE(lock_dir.stat().st_mode), 0o700)
            self.assertEqual(stat.S_IMODE(lock_file.stat().st_mode), 0o600)
            self.assertEqual(stat.S_IMODE((root / "current/web/index.html").stat().st_mode), 0o644)

            lock_ino = lock_file.stat().st_ino
            res2 = run_shell_install(archive2, rev2, digest2)
            self.assertEqual(res2.returncode, 0, res2.stderr)
            self.assertEqual(lock_file.stat().st_ino, lock_ino)
            self.assertEqual((root / "current/web/index.html").read_bytes(), b"<html>v2</html>")

            # Contended deploy lock returns EX_TEMPFAIL (75) without mutating current or leaving staging dirs.
            lock_fd = os.open(lock_file, os.O_RDWR | os.O_CLOEXEC)
            try:
                fcntl.flock(lock_fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
                busy = run_shell_install(archive3, rev3, digest3)
            finally:
                os.close(lock_fd)
            self.assertEqual(busy.returncode, 75, busy.stderr)
            self.assertIn("event=web_release_lock_busy", busy.stderr)
            self.assertEqual((root / "current/web/index.html").read_bytes(), b"<html>v2</html>")
            self.assertEqual(list((root / "releases").glob(".stage.*")), [])

            # Contended directory mirror lock returns EX_TEMPFAIL (75) without switching current
            # or leaving an unactivated release/staging directory behind.
            dir_fd = os.open(directory, os.O_RDONLY | os.O_DIRECTORY | os.O_CLOEXEC)
            try:
                fcntl.flock(dir_fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
                dir_busy = run_shell_install(archive3, rev3, digest3)
            finally:
                os.close(dir_fd)
            self.assertEqual(dir_busy.returncode, 75, dir_busy.stderr)
            self.assertIn("event=web_directory_lock_busy", dir_busy.stderr)
            self.assertEqual((root / "current/web/index.html").read_bytes(), b"<html>v2</html>")
            self.assertFalse((root / "releases" / f"{rev3}-{digest3}").exists())
            self.assertEqual(list((root / "releases").glob(".stage.*")), [])

            # Symlinks at the lock file or lock directory fail closed.
            target_file = work / "target-lock"
            target_file.write_text("", encoding="utf-8")
            lock_file.unlink()
            os.symlink(target_file, lock_file)
            sym_file_res = run_shell_install(archive3, rev3, digest3)
            self.assertEqual(sym_file_res.returncode, 1)
            self.assertIn("lock file must not be a symlink", sym_file_res.stderr)

            shutil.rmtree(lock_dir)
            target_dir = work / "target-lock-dir"
            target_dir.mkdir()
            os.symlink(target_dir, lock_dir)
            sym_dir_res = run_shell_install(archive3, rev3, digest3)
            self.assertEqual(sym_dir_res.returncode, 1)
            self.assertIn("lock directory must not be a symlink", sym_dir_res.stderr)

    def test_shell_wrapper_isolates_python_from_cwd_and_environment(self):
        if sys.platform != "linux" and (shutil.which("bash") is None or shutil.which("flock") is None):
            self.skipTest("bash and flock are required for shell wrapper isolation tests")

        with tempfile.TemporaryDirectory() as tmp:
            work = Path(tmp)
            root = work / "srv"
            script_copy, env, runuser_log = self._prepare_shell_installer(work, root)

            directory = root / "directory"
            directory.mkdir(parents=True)
            os.chmod(root, 0o755)
            os.chmod(directory, 0o755)

            sentinel = work / "hijacked"
            decoy_code = (
                f"with open({str(sentinel)!r}, 'w', encoding='utf-8') as handle:\n"
                f"    handle.write('pwned')\n"
                f"raise SystemExit('decoy module imported')\n"
            )
            decoy_cwd = work / "decoy-cwd"
            decoy_pypath = work / "decoy-pypath"
            decoy_cwd.mkdir()
            decoy_pypath.mkdir()
            for directory_path in (decoy_cwd, decoy_pypath):
                for module_name in ("gzip.py", "pathlib.py"):
                    (directory_path / module_name).write_text(decoy_code, encoding="utf-8")

            userbase = work / "userbase"
            user_site = Path(
                sysconfig.get_path(
                    "purelib",
                    scheme=sysconfig.get_preferred_scheme("user"),
                    vars={"userbase": str(userbase)},
                )
            )
            user_site.mkdir(parents=True)
            (user_site / "usercustomize.py").write_text(decoy_code, encoding="utf-8")

            env["PYTHONPATH"] = str(decoy_pypath)
            env["PYTHONUSERBASE"] = str(userbase)

            archive = work / "web-isolated.tar.gz"
            digest = make_archive(archive, {"web/index.html": b"<html>isolated</html>"})
            rev = f"{9:040x}"
            with archive.open("rb") as archive_stdin:
                res = subprocess.run(
                    ["bash", str(script_copy), rev, digest],
                    stdin=archive_stdin,
                    cwd=decoy_cwd,
                    env=env,
                    check=False,
                    capture_output=True,
                    text=True,
                    timeout=15,
                )

            self.assertEqual(res.returncode, 0, res.stderr)
            self.assertFalse(sentinel.exists())
            self.assertIn(f"event=web_release_installed revision={rev} sha256={digest}", res.stdout)
            self.assertEqual((root / "current/web/index.html").read_bytes(), b"<html>isolated</html>")
            self.assertTrue(runuser_log.is_file())

    def test_shell_wrapper_verifies_mirror_in_stage_without_polluting_rollback_pool(self):
        if sys.platform != "linux" and (shutil.which("bash") is None or shutil.which("flock") is None):
            self.skipTest("bash and flock are required for shell wrapper staging tests")

        with tempfile.TemporaryDirectory() as tmp:
            work = Path(tmp)
            root = work / "srv"
            script_copy, base_env, runuser_log = self._prepare_shell_installer(work, root)
            directory = root / "directory"
            directory.mkdir(parents=True)
            os.chmod(root, 0o755)
            os.chmod(directory, 0o755)

            def build_release(tag: int) -> tuple[Path, str, str, Path]:
                archive = work / f"web-{tag}.tar.gz"
                digest = make_archive(
                    archive,
                    {
                        "web/index.html": f"<html>v{tag}</html>".encode(),
                        "web/.well-known/windshare-network": f'{{"tag":{tag}}}\n'.encode(),
                    },
                )
                rev = f"{tag:040x}"
                return archive, rev, digest, root / "releases" / f"{rev}-{digest}"

            def run_install(
                archive: Path,
                rev: str,
                digest: str,
                *,
                extra_env: dict[str, str] | None = None,
            ) -> subprocess.CompletedProcess[str]:
                env = base_env.copy()
                if extra_env:
                    env.update(extra_env)
                with archive.open("rb") as archive_stdin:
                    return subprocess.run(
                        ["bash", str(script_copy), rev, digest],
                        stdin=archive_stdin,
                        env=env,
                        check=False,
                        capture_output=True,
                        text=True,
                        timeout=15,
                    )

            a1, rev1, dig1, r1 = build_release(1)
            a2, rev2, dig2, r2 = build_release(2)
            a3, rev3, dig3, r3 = build_release(3)
            a4a, rev4a, dig4a, r4a = build_release(41)
            a4b, rev4b, dig4b, r4b = build_release(42)
            a5, rev5, dig5, r5 = build_release(5)

            # Mirror reconciliation runs against the world-readable staged candidate before
            # destination is created in releases/.
            res1 = run_install(
                a1,
                rev1,
                dig1,
                extra_env={
                    "MOCK_RUNUSER_FORBID_PATH": str(r1),
                    "MOCK_RUNUSER_ASSERT_BUNDLE_PERMS": "1",
                },
            )
            self.assertEqual(res1.returncode, 0, res1.stderr)
            self.assertIn(f"--bundle {root / 'releases'}/.stage.", runuser_log.read_text(encoding="utf-8"))
            self.assertEqual(run_install(a2, rev2, dig2).returncode, 0)
            self.assertEqual(run_install(a3, rev3, dig3).returncode, 0)

            os.utime(r1, ns=(1_000_000_000, 1_000_000_000))
            os.utime(r2, ns=(2_000_000_000, 2_000_000_000))
            os.utime(r3, ns=(3_000_000_000, 3_000_000_000))

            # Two failed mirror reconciliations must neither create release dirs nor leave .stage.* dirs.
            for archive, rev, dig, dest in [(a4a, rev4a, dig4a, r4a), (a4b, rev4b, dig4b, r4b)]:
                failed = run_install(archive, rev, dig, extra_env={"MOCK_RUNUSER_EXIT": "1"})
                self.assertEqual(failed.returncode, 1)
                self.assertFalse(dest.exists())
                self.assertEqual(list((root / "releases").glob(".stage.*")), [])
            self.assertEqual((root / "current/web/index.html").read_bytes(), b"<html>v3</html>")

            # A failed re-activation of an existing release must not bump its mtime.
            failed_redeploy = run_install(a1, rev1, dig1, extra_env={"MOCK_RUNUSER_EXIT": "1"})
            self.assertEqual(failed_redeploy.returncode, 1)
            self.assertEqual(r1.stat().st_mtime_ns, 1_000_000_000)
            self.assertEqual((root / "current/web/index.html").read_bytes(), b"<html>v3</html>")
            self.assertEqual(list((root / "releases").glob(".stage.*")), [])

            # Directory symlink rejection must fail before promoting into releases/.
            real_dir_target = work / "dir-symlink-target"
            real_dir_target.mkdir()
            directory.rmdir()
            os.symlink(real_dir_target, directory)
            try:
                sym_dir_fail = run_install(a4a, rev4a, dig4a)
                self.assertEqual(sym_dir_fail.returncode, 1)
                self.assertIn("Directory mirror path must not be a symlink", sym_dir_fail.stderr)
                self.assertFalse(r4a.exists())
                self.assertEqual(list((root / "releases").glob(".stage.*")), [])
            finally:
                directory.unlink()
                directory.mkdir()
                os.chmod(directory, 0o755)

            # A symlink at destination must fail closed before running mirror reconciliation.
            log_before_sym_dest = runuser_log.read_text(encoding="utf-8")
            os.symlink(r3, r4a)
            try:
                sym_dest_fail = run_install(a4a, rev4a, dig4a)
                self.assertEqual(sym_dest_fail.returncode, 1)
                self.assertIn("release path must be a non-symlink directory", sym_dest_fail.stderr)
                self.assertEqual(runuser_log.read_text(encoding="utf-8"), log_before_sym_dest)
                self.assertEqual(list((root / "releases").glob(".stage.*")), [])
            finally:
                r4a.unlink()

            # Next successful deploy prunes only oldest healthy r1 and keeps healthy rollback targets r2 & r3.
            res5 = run_install(a5, rev5, dig5)
            self.assertEqual(res5.returncode, 0, res5.stderr)
            self.assertIn("pruned=1", res5.stdout)
            self.assertFalse(r1.exists())
            self.assertFalse(r4a.exists())
            self.assertFalse(r4b.exists())
            self.assertTrue(r2.is_dir() and r3.is_dir() and r5.is_dir())
            self.assertEqual((root / "current/web/index.html").read_bytes(), b"<html>v5</html>")

            # Idempotent redeploy/rollback to an already-retained release updates mtime and switches current.
            rollback = run_install(a2, rev2, dig2)
            self.assertEqual(rollback.returncode, 0, rollback.stderr)
            self.assertIn("pruned=0", rollback.stdout)
            self.assertEqual((root / "current/web/index.html").read_bytes(), b"<html>v2</html>")
            self.assertGreater(r2.stat().st_mtime_ns, 3_000_000_000)
            self.assertEqual(list((root / "releases").glob(".stage.*")), [])

            # Unprovisioned host (no directory/) still promotes and switches without invoking runuser.
            directory.rmdir()
            runuser_log.unlink()
            unprov = run_install(a4a, rev4a, dig4a)
            self.assertEqual(unprov.returncode, 0, unprov.stderr)
            self.assertFalse(runuser_log.exists())
            self.assertEqual((root / "current/web/index.html").read_bytes(), b"<html>v41</html>")
            self.assertTrue(r4a.is_dir())


if __name__ == "__main__":
    unittest.main()
