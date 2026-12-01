import contextlib
import hashlib
import io
import os
from pathlib import Path
import re
import subprocess
import sys
import tarfile
import tempfile
import unittest


INSTALL_SCRIPT = Path(__file__).resolve().with_name("install-web.sh")
HEREDOC_PATTERN = re.compile(r"<<'PY'\r?\n(.*?)\r?\nPY(?:\r?\n|$)", re.DOTALL)


def load_embedded_python_blocks() -> tuple[str, str]:
    blocks = HEREDOC_PATTERN.findall(INSTALL_SCRIPT.read_text(encoding="utf-8"))
    if len(blocks) != 2:
        raise AssertionError(f"Expected 2 embedded Python blocks in install-web.sh, found {len(blocks)}")
    return blocks[0], blocks[1]


EXTRACT_BLOCK, PRUNE_BLOCK = load_embedded_python_blocks()


def run_block(code: str, *args: str) -> subprocess.CompletedProcess[str]:
    return subprocess.run(
        [sys.executable, "-c", code, *args],
        check=False,
        capture_output=True,
        text=True,
        timeout=10,
    )


def load_extract_namespace() -> dict[str, object]:
    namespace: dict[str, object] = {"__name__": "windshare_install_web_test"}
    exec(compile(EXTRACT_BLOCK, str(INSTALL_SCRIPT), "exec"), namespace)
    return namespace


def make_archive(path: Path, entries: dict[str, bytes]) -> str:
    with tarfile.open(path, "w:gz") as archive:
        for name, data in entries.items():
            info = tarfile.TarInfo(name)
            info.size = len(data)
            archive.addfile(info, io.BytesIO(data))
    return hashlib.sha256(path.read_bytes()).hexdigest()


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

        extracted = run_block(EXTRACT_BLOCK, str(archive_path), digest, str(candidate))
        self.assertEqual(extracted.returncode, 0, extracted.stderr)

        destination = releases / release_dirname(tag_index, digest)
        if not destination.exists():
            candidate.rename(destination)
        os.utime(destination, ns=(mtime_ns, mtime_ns))

        pruned = run_block(PRUNE_BLOCK, str(releases), str(destination), str(retain))
        self.assertEqual(pruned.returncode, 0, pruned.stderr)
        return destination, int(pruned.stdout.strip())

    def test_prunes_stale_web_releases_without_touching_downloads_mirror(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            downloads = root / "downloads"
            (downloads / "v0.1.3").mkdir(parents=True)
            (downloads / "v0.1.3/windshare-v0.1.3-linux-amd64.tar.gz").write_bytes(b"binary")
            (downloads / "latest").write_text("v0.1.3\n", encoding="utf-8")

            r1, p1 = self._install_release(root, tag_index=1, mtime_ns=1_000_000_000)
            r2, p2 = self._install_release(root, tag_index=2, mtime_ns=2_000_000_000)
            r3, p3 = self._install_release(root, tag_index=3, mtime_ns=3_000_000_000)
            r4, p4 = self._install_release(root, tag_index=4, mtime_ns=4_000_000_000)

            self.assertEqual((p1, p2, p3, p4), (0, 0, 0, 1))
            self.assertFalse(r1.exists())
            self.assertTrue(r2.is_dir() and r3.is_dir() and r4.is_dir())
            self.assertEqual(list((root / "releases").glob(".artifact.*")), [])
            # Independent regional downloads remain completely untouched by web deploys.
            self.assertEqual((downloads / "latest").read_text(encoding="utf-8"), "v0.1.3\n")
            self.assertEqual(
                (downloads / "v0.1.3/windshare-v0.1.3-linux-amd64.tar.gz").read_bytes(),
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
                result = run_block(EXTRACT_BLOCK, str(archive_path), digest, str(candidate))
                self.assertNotEqual(result.returncode, 0, label)
                self.assertIn(expected_err, result.stderr)

    def test_rejects_checksum_mismatch_symlinks_and_non_regular_inputs_without_blocking(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            real_archive = root / "real.tar.gz"
            real_digest = make_archive(real_archive, {"web/index.html": b"<html/>"})

            # Checksum mismatch must fail before extracting anything.
            stage_bad_sha = root / "stage-bad-sha"
            stage_bad_sha.mkdir()
            res_bad_sha = run_block(EXTRACT_BLOCK, str(real_archive), "0" * 64, str(stage_bad_sha))
            self.assertEqual(res_bad_sha.returncode, 1)
            self.assertIn("Web artifact checksum mismatch", res_bad_sha.stderr)
            self.assertEqual(list(stage_bad_sha.iterdir()), [])

            # Symlinked artifact must be rejected via O_NOFOLLOW.
            sym_archive = root / "sym.tar.gz"
            os.symlink(real_archive, sym_archive)
            stage_sym = root / "stage-sym"
            stage_sym.mkdir()
            res_sym = run_block(EXTRACT_BLOCK, str(sym_archive), real_digest, str(stage_sym))
            self.assertEqual(res_sym.returncode, 2)
            self.assertIn("must not be a symlink", res_sym.stderr)

            # Symlinked parent directory must be rejected via O_DIRECTORY | O_NOFOLLOW.
            real_dir = root / "real-dir"
            real_dir.mkdir()
            nested_archive = real_dir / "nested.tar.gz"
            nested_digest = make_archive(nested_archive, {"web/index.html": b"<html/>"})
            sym_dir = root / "sym-dir"
            os.symlink(real_dir, sym_dir)
            stage_sym_dir = root / "stage-sym-dir"
            stage_sym_dir.mkdir()
            res_sym_dir = run_block(EXTRACT_BLOCK, str(sym_dir / "nested.tar.gz"), nested_digest, str(stage_sym_dir))
            self.assertEqual(res_sym_dir.returncode, 2)
            self.assertIn("must be a non-symlink directory", res_sym_dir.stderr)

            # Unopened FIFO must fail immediately via O_NONBLOCK + fstat(S_ISREG) instead of hanging.
            fifo_path = root / "artifact.fifo"
            os.mkfifo(fifo_path)
            stage_fifo = root / "stage-fifo"
            stage_fifo.mkdir()
            res_fifo = run_block(EXTRACT_BLOCK, str(fifo_path), real_digest, str(stage_fifo))
            self.assertEqual(res_fifo.returncode, 2)
            self.assertIn("Expected regular file", res_fifo.stderr)

            # Directory passed as artifact path must be rejected.
            stage_dir_input = root / "stage-dir-input"
            stage_dir_input.mkdir()
            res_dir = run_block(EXTRACT_BLOCK, str(real_dir), real_digest, str(stage_dir_input))
            self.assertEqual(res_dir.returncode, 2)
            self.assertIn("Expected regular file", res_dir.stderr)

            self.assertEqual(list(root.glob(".artifact.*")), [])

    def test_enforces_archive_size_extracted_size_and_member_limits(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            # Production MAX_ARCHIVE_BYTES cap rejects an oversized sparse file without writing it out.
            sparse_archive = root / "sparse.tar.gz"
            with sparse_archive.open("wb") as handle:
                handle.truncate(64 * 1024 * 1024 + 1)
            stage_sparse = root / "stage-sparse"
            stage_sparse.mkdir()
            res_sparse = run_block(EXTRACT_BLOCK, str(sparse_archive), "0" * 64, str(stage_sparse))
            self.assertEqual(res_sparse.returncode, 1)
            self.assertIn("exceeds maximum size", res_sparse.stderr)

            # Extracted byte cap rejects a highly compressible payload (gzip bomb defense).
            ns = load_extract_namespace()
            ns["MAX_EXTRACTED_BYTES"] = 1024
            bomb_archive = root / "bomb.tar.gz"
            bomb_digest = make_archive(bomb_archive, {"web/index.html": b"\x00" * 4096})
            stage_bomb = root / "stage-bomb"
            stage_bomb.mkdir()
            bomb_err = io.StringIO()
            with contextlib.redirect_stderr(bomb_err), self.assertRaises(SystemExit) as bomb_exc:
                ns["main"]([str(bomb_archive), bomb_digest, str(stage_bomb)])
            self.assertEqual(bomb_exc.exception.code, 1)
            self.assertIn("exceeds maximum extracted size", bomb_err.getvalue())
            self.assertEqual(list(stage_bomb.iterdir()), [])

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
            many_err = io.StringIO()
            with contextlib.redirect_stderr(many_err), self.assertRaises(SystemExit) as many_exc:
                ns["main"]([str(many_archive), many_digest, str(stage_many)])
            self.assertEqual(many_exc.exception.code, 1)
            self.assertIn("exceeds maximum member count", many_err.getvalue())
            self.assertEqual(list(stage_many.iterdir()), [])


if __name__ == "__main__":
    unittest.main()
