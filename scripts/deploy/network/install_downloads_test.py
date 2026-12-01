import contextlib
import hashlib
import io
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
        timeout=10,
    )


def load_module_namespace() -> dict[str, object]:
    namespace: dict[str, object] = {"__name__": "windshare_install_downloads_test"}
    exec(compile(PYTHON_BLOCK, str(INSTALL_SCRIPT), "exec"), namespace)
    return namespace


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


@unittest.skipUnless(os.name == "posix", "Host installer targets Linux/POSIX fd APIs")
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

    def test_rejects_symlinks_and_non_regular_files_without_blocking(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            downloads = root / "downloads"
            downloads.mkdir()

            # Symlinked staging directory is rejected via O_DIRECTORY | O_NOFOLLOW.
            real_stage_in = root / "real-in"
            sums_sha = build_stage_bundle(real_stage_in, "v0.1.9", {"windshare-v0.1.9-linux-amd64.tar.gz": b"ok"})
            sym_stage_in = root / "sym-in"
            os.symlink(real_stage_in, sym_stage_in)
            stage_dir = root / "stage-sym-dir"
            stage_dir.mkdir()
            res_sym_dir = run_engine("install", downloads, stage_dir, 3, "v0.1.9", str(sym_stage_in), sums_sha)
            self.assertEqual(res_sym_dir.returncode, 2)
            self.assertIn("must be a non-symlink directory", res_sym_dir.stderr)

            # FIFO passed as staging directory fails immediately instead of blocking.
            fifo_dir = root / "fifo-as-dir"
            os.mkfifo(fifo_dir)
            stage_fifo_dir = root / "stage-fifo-dir"
            stage_fifo_dir.mkdir()
            res_fifo_dir = run_engine("install", downloads, stage_fifo_dir, 3, "v0.1.9", str(fifo_dir), sums_sha)
            self.assertEqual(res_fifo_dir.returncode, 2)
            self.assertIn("must be a non-symlink directory", res_fifo_dir.stderr)

            # Symlinked asset (even with a matching digest in SHA256SUMS) is rejected via dir_fd + O_NOFOLLOW.
            secret_file = root / "secret.txt"
            secret_file.write_bytes(b"root-secret-material")
            sym_asset_in = root / "sym-asset-in"
            sym_asset_in.mkdir()
            asset_name = "windshare-v0.1.9-linux-amd64.tar.gz"
            os.symlink(secret_file, sym_asset_in / asset_name)
            sums_bytes = f"{sha256_bytes(b'root-secret-material')}  {asset_name}\n".encode("utf-8")
            (sym_asset_in / "SHA256SUMS").write_bytes(sums_bytes)
            stage_sym_asset = root / "stage-sym-asset"
            stage_sym_asset.mkdir()
            res_sym_asset = run_engine(
                "install", downloads, stage_sym_asset, 3, "v0.1.9", str(sym_asset_in), sha256_bytes(sums_bytes)
            )
            self.assertEqual(res_sym_asset.returncode, 1)
            self.assertIn("must not be a symlink", res_sym_asset.stderr)
            self.assertFalse((downloads / "v0.1.9").exists())

            # Unopened FIFO in place of an asset fails immediately via O_NONBLOCK + fstat(S_ISREG).
            fifo_asset_in = root / "fifo-asset-in"
            fifo_asset_in.mkdir()
            os.mkfifo(fifo_asset_in / asset_name)
            (fifo_asset_in / "SHA256SUMS").write_bytes(sums_bytes)
            stage_fifo_asset = root / "stage-fifo-asset"
            stage_fifo_asset.mkdir()
            res_fifo_asset = run_engine(
                "install", downloads, stage_fifo_asset, 3, "v0.1.9", str(fifo_asset_in), sha256_bytes(sums_bytes)
            )
            self.assertEqual(res_fifo_asset.returncode, 1)
            self.assertIn("Expected regular file", res_fifo_asset.stderr)

            # Unopened FIFO in place of SHA256SUMS also fails immediately.
            fifo_sums_in = root / "fifo-sums-in"
            fifo_sums_in.mkdir()
            os.mkfifo(fifo_sums_in / "SHA256SUMS")
            stage_fifo_sums = root / "stage-fifo-sums"
            stage_fifo_sums.mkdir()
            res_fifo_sums = run_engine(
                "install", downloads, stage_fifo_sums, 3, "v0.1.9", str(fifo_sums_in), "0" * 64
            )
            self.assertEqual(res_fifo_sums.returncode, 1)
            self.assertIn("Expected regular file", res_fifo_sums.stderr)

    def test_enforces_checksums_asset_and_release_size_limits(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            downloads = root / "downloads"
            downloads.mkdir()

            # Production MAX_CHECKSUMS_BYTES rejects an oversized sparse SHA256SUMS immediately.
            big_sums_in = root / "big-sums-in"
            big_sums_in.mkdir()
            with (big_sums_in / "SHA256SUMS").open("wb") as handle:
                handle.truncate(1024 * 1024 + 1)
            stage_big_sums = root / "stage-big-sums"
            stage_big_sums.mkdir()
            res_big_sums = run_engine("install", downloads, stage_big_sums, 3, "v0.1.9", str(big_sums_in), "0" * 64)
            self.assertEqual(res_big_sums.returncode, 1)
            self.assertIn("SHA256SUMS exceeds maximum size", res_big_sums.stderr)

            # Production MAX_ASSET_BYTES rejects an oversized sparse asset immediately without writing it out.
            big_asset_in = root / "big-asset-in"
            big_asset_in.mkdir()
            asset_name = "windshare-v0.1.9-linux-amd64.tar.gz"
            with (big_asset_in / asset_name).open("wb") as handle:
                handle.truncate(512 * 1024 * 1024 + 1)
            sums_bytes = f"{'a' * 64}  {asset_name}\n".encode("utf-8")
            (big_asset_in / "SHA256SUMS").write_bytes(sums_bytes)
            stage_big_asset = root / "stage-big-asset"
            stage_big_asset.mkdir()
            res_big_asset = run_engine(
                "install", downloads, stage_big_asset, 3, "v0.1.9", str(big_asset_in), sha256_bytes(sums_bytes)
            )
            self.assertEqual(res_big_asset.returncode, 1)
            self.assertIn("Asset exceeds maximum size", res_big_asset.stderr)

            # Cumulative MAX_RELEASE_TOTAL_BYTES rejects a release whose assets collectively exceed the budget.
            ns = load_module_namespace()
            ns["MAX_ASSET_BYTES"] = 16
            ns["MAX_RELEASE_TOTAL_BYTES"] = 24
            total_in = root / "total-in"
            total_sha = build_stage_bundle(
                total_in,
                "v0.1.9",
                {
                    "windshare-v0.1.9-linux-amd64.tar.gz": b"0123456789abcdef",
                    "windshare-v0.1.9-darwin-arm64.tar.gz": b"fedcba9876543210",
                },
            )
            stage_total = root / "stage-total"
            stage_total.mkdir()
            total_err = io.StringIO()
            with contextlib.redirect_stderr(total_err), self.assertRaises(SystemExit) as total_exc:
                ns["main"](["install", str(downloads), str(stage_total), "3", "v0.1.9", str(total_in), total_sha])
            self.assertEqual(total_exc.exception.code, 1)
            self.assertIn("Release exceeds maximum total size", total_err.getvalue())
            self.assertFalse((downloads / "v0.1.9").exists())

            # MAX_RELEASE_ASSETS rejects manifests with too many client entries.
            ns = load_module_namespace()
            ns["MAX_RELEASE_ASSETS"] = 1
            many_in = root / "many-in"
            many_sha = build_stage_bundle(
                many_in,
                "v0.1.9",
                {
                    "windshare-v0.1.9-linux-amd64.tar.gz": b"a",
                    "windshare-v0.1.9-darwin-arm64.tar.gz": b"b",
                },
            )
            stage_many = root / "stage-many"
            stage_many.mkdir()
            many_err = io.StringIO()
            with contextlib.redirect_stderr(many_err), self.assertRaises(SystemExit) as many_exc:
                ns["main"](["install", str(downloads), str(stage_many), "3", "v0.1.9", str(many_in), many_sha])
            self.assertEqual(many_exc.exception.code, 1)
            self.assertIn("Too many client download entries", many_err.getvalue())


if __name__ == "__main__":
    unittest.main()
