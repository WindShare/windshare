import hashlib
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import tempfile
import unittest


INSTALL_SCRIPT = Path(__file__).resolve().with_name("install-downloads.sh")
HEREDOC_PATTERN = re.compile(r"<<'PY'\r?\n(.*?)\r?\nPY(?:\r?\n|$)", re.DOTALL)


def load_embedded_python_block() -> str:
    blocks = HEREDOC_PATTERN.findall(INSTALL_SCRIPT.read_text(encoding="utf-8"))
    if len(blocks) != 1:
        raise AssertionError(f"Expected 1 embedded Python block in install-downloads.sh, found {len(blocks)}")
    return blocks[0]


PYTHON_BLOCK = load_embedded_python_block()


def sha256_bytes(data: bytes) -> str:
    return hashlib.sha256(data).hexdigest()


def run_engine(mode: str, downloads_dir: Path, stage_dir: Path, retain: int, *args: str) -> subprocess.CompletedProcess[str]:
    return subprocess.run(
        [sys.executable, "-c", PYTHON_BLOCK, mode, str(downloads_dir), str(stage_dir), str(retain), *args],
        check=False,
        capture_output=True,
        text=True,
    )


def build_stage_bundle(
    stage_input: Path,
    version: str,
    client_assets: dict[str, bytes],
    *,
    extra_checksum_entries: dict[str, bytes] | None = None,
) -> str:
    stage_input.mkdir(parents=True, exist_ok=True)
    lines = []
    for name, data in sorted(client_assets.items()):
        (stage_input / name).write_bytes(data)
        lines.append(f"{sha256_bytes(data)}  {name}")
    for name, data in sorted((extra_checksum_entries or {}).items()):
        lines.append(f"{sha256_bytes(data)}  {name}")
    sums_bytes = ("\n".join(lines) + "\n").encode("utf-8")
    (stage_input / "SHA256SUMS").write_bytes(sums_bytes)
    return sha256_bytes(sums_bytes)


class InstallDownloadsTests(unittest.TestCase):
    def test_installs_verifies_retains_prunes_and_activates_rollback(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            downloads = root / "downloads"
            downloads.mkdir()

            def install_version(version: str, payload: bytes, mtime_ns: int) -> subprocess.CompletedProcess[str]:
                incoming = root / f"incoming-{version}"
                stage = root / f"stage-{version}"
                stage.mkdir()
                sums_sha = build_stage_bundle(
                    incoming,
                    version,
                    {
                        f"windshare-{version}-windows-amd64.zip": payload,
                        f"windshare-{version}-darwin-arm64.tar.gz": payload + b"-mac",
                    },
                    extra_checksum_entries={
                        f"windshare-{version}-source.zip": b"source-not-mirrored",
                        f"wsrelay-{version}-linux-amd64.tar.gz": b"relay-not-mirrored",
                    },
                )
                result = run_engine("install", downloads, stage, 3, version, str(incoming), sums_sha)
                if result.returncode == 0:
                    os.utime(downloads / version, ns=(mtime_ns, mtime_ns))
                return result

            r1 = install_version("v0.1.6", b"bin-016", 1_000_000_000)
            self.assertEqual(r1.returncode, 0, r1.stderr)
            self.assertIn("event=downloads_installed version=v0.1.6 assets=2 retained=1 pruned=0", r1.stdout)
            self.assertEqual((downloads / "latest").read_text(encoding="utf-8"), "v0.1.6\n")
            self.assertEqual(
                json.loads((downloads / "manifest.json").read_text(encoding="utf-8")),
                {
                    "version": "v0.1.6",
                    "files": [
                        "windshare-v0.1.6-darwin-arm64.tar.gz",
                        "windshare-v0.1.6-windows-amd64.zip",
                    ],
                },
            )

            self.assertEqual(install_version("v0.1.7", b"bin-017", 2_000_000_000).returncode, 0)
            self.assertEqual(install_version("v0.1.8", b"bin-018", 3_000_000_000).returncode, 0)
            r4 = install_version("v0.1.9", b"bin-019", 4_000_000_000)
            self.assertEqual(r4.returncode, 0, r4.stderr)
            self.assertIn("retained=3 pruned=1", r4.stdout)
            self.assertFalse((downloads / "v0.1.6").exists())
            self.assertTrue((downloads / "v0.1.7").is_dir())
            self.assertTrue((downloads / "v0.1.8").is_dir())
            self.assertTrue((downloads / "v0.1.9").is_dir())
            self.assertEqual((downloads / "latest").read_text(encoding="utf-8"), "v0.1.9\n")

            # Roll back to a retained version after verifying on-disk checksums.
            stage_rb = root / "stage-rb"
            stage_rb.mkdir()
            rb = run_engine("activate", downloads, stage_rb, 3, "v0.1.7")
            self.assertEqual(rb.returncode, 0, rb.stderr)
            self.assertIn("event=downloads_activated version=v0.1.7 assets=2", rb.stdout)
            self.assertEqual((downloads / "latest").read_text(encoding="utf-8"), "v0.1.7\n")
            self.assertEqual(
                json.loads((downloads / "manifest.json").read_text(encoding="utf-8"))["version"],
                "v0.1.7",
            )

    def test_fails_closed_on_checksum_mismatch_and_preserves_live_pointers(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            downloads = root / "downloads"
            downloads.mkdir()

            good_in = root / "in-good"
            good_stage = root / "stage-good"
            good_stage.mkdir()
            good_sha = build_stage_bundle(good_in, "v0.1.8", {"windshare-v0.1.8-linux-amd64.tar.gz": b"good"})
            self.assertEqual(run_engine("install", downloads, good_stage, 3, "v0.1.8", str(good_in), good_sha).returncode, 0)

            bad_in = root / "in-bad"
            bad_stage = root / "stage-bad"
            bad_stage.mkdir()
            bad_sha = build_stage_bundle(bad_in, "v0.1.9", {"windshare-v0.1.9-linux-amd64.tar.gz": b"expected"})
            (bad_in / "windshare-v0.1.9-linux-amd64.tar.gz").write_bytes(b"corrupted")
            res = run_engine("install", downloads, bad_stage, 3, "v0.1.9", str(bad_in), bad_sha)
            self.assertNotEqual(res.returncode, 0)
            self.assertIn("Asset checksum mismatch", res.stderr)
            self.assertFalse((downloads / "v0.1.9").exists())
            self.assertEqual((downloads / "latest").read_text(encoding="utf-8"), "v0.1.8\n")

            # Tampered SHA256SUMS digest is also rejected.
            bad_stage2 = root / "stage-bad2"
            bad_stage2.mkdir()
            res2 = run_engine("install", downloads, bad_stage2, 3, "v0.1.9", str(bad_in), "0" * 64)
            self.assertNotEqual(res2.returncode, 0)
            self.assertIn("SHA256SUMS checksum mismatch", res2.stderr)

            # Corrupting a retained version prevents rollback activation.
            (downloads / "v0.1.8/windshare-v0.1.8-linux-amd64.tar.gz").write_bytes(b"tampered")
            rb_stage = root / "stage-rb-fail"
            rb_stage.mkdir()
            rb_fail = run_engine("activate", downloads, rb_stage, 3, "v0.1.8")
            self.assertNotEqual(rb_fail.returncode, 0)
            self.assertIn("Retained asset checksum mismatch", rb_fail.stderr)


if __name__ == "__main__":
    unittest.main()
