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
    )


def make_archive(path: Path, entries: dict[str, bytes]) -> str:
    with tarfile.open(path, "w:gz") as archive:
        for name, data in entries.items():
            info = tarfile.TarInfo(name)
            info.size = len(data)
            archive.addfile(info, io.BytesIO(data))
    return hashlib.sha256(path.read_bytes()).hexdigest()


def release_dirname(tag_index: int, sha256: str) -> str:
    return f"{tag_index:040x}-{sha256}"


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

        extracted = run_block(EXTRACT_BLOCK, str(archive_path), str(candidate))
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
                make_archive(archive_path, entries)
                candidate = root / f"stage-{label}"
                candidate.mkdir()
                result = run_block(EXTRACT_BLOCK, str(archive_path), str(candidate))
                self.assertNotEqual(result.returncode, 0, label)
                self.assertIn(expected_err, result.stderr)


if __name__ == "__main__":
    unittest.main()
