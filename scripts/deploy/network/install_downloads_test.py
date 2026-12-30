import contextlib
import hashlib
import io
import json
import os
from pathlib import Path
import re
import shlex
import shutil
import stat
import subprocess
import sys
import sysconfig
import tempfile
import unittest

if os.name == "posix":
    import fcntl
else:
    fcntl = None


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
    def test_reinstall_and_rollback_preserve_all_client_archives_across_rename(self):
        fixture = INSTALL_SCRIPT.parents[3] / "testdata/release/client-downloads.json"
        releases = json.loads(fixture.read_text(encoding="utf-8"))
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            downloads = root / "downloads"
            downloads.mkdir()
            for release in releases:
                version = release["version"]
                assets = {name: name.encode() for name in release["desktop"] + release["cli"]}
                incoming = root / version
                digest = build_stage_bundle(
                    incoming, version, assets,
                    extra_checksum_entries={name: b"not mirrored" for name in release["excluded"]},
                )
                # A re-stage must not prune any archives already served at immutable URLs.
                build_stage_bundle(downloads / version, version, assets)
                stage = root / f"stage-{version}"
                stage.mkdir()
                result = run_engine("install", downloads, stage, 3, version, str(incoming), digest)
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual({p.name for p in (downloads / version).iterdir()}, {*assets, "SHA256SUMS"})
                self.assertEqual(json.loads((downloads / "manifest.json").read_text())["files"], sorted(assets))

            retained = releases[0]
            rollback = root / "rollback"
            rollback.mkdir()
            result = run_engine("activate", downloads, rollback, 3, retained["version"])
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(json.loads((downloads / "manifest.json").read_text()), {
                "version": retained["version"], "files": sorted(retained["cli"] + retained["desktop"]),
            })

            # Once the frontend has rolled back, neither entry point may silently
            # switch its /latest pointer back to packages it cannot install.
            web = root / "current/web"
            web.mkdir(parents=True)
            version = releases[-1]["version"]
            incoming = root / version
            digest = sha256_bytes((incoming / "SHA256SUMS").read_bytes())
            for mode, args in [("activate", [version]), ("install", [version, str(incoming), digest])]:
                stage = root / f"blocked-{mode}"
                stage.mkdir()
                result = run_engine(mode, downloads, stage, 3, *args)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("event=downloads_layout_incompatible", result.stderr)
                self.assertEqual((downloads / "latest").read_text().strip(), retained["version"])
                self.assertEqual(json.loads((downloads / "manifest.json").read_text())["version"], retained["version"])
            layout = INSTALL_SCRIPT.parents[3] / "scripts/ci/_releaseassets/layout"
            shutil.copyfile(layout, web / "release-layout")
            restore = root / "restore"
            restore.mkdir()
            result = run_engine("activate", downloads, restore, 3, version)
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual((downloads / "latest").read_text().strip(), version)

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
                        f"windshare-cli-{version}-windows-x64.zip": payload,
                        f"windshare-cli-{version}-darwin-arm64.tar.gz": payload + b"-mac",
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
                        "windshare-cli-v0.1.6-darwin-arm64.tar.gz",
                        "windshare-cli-v0.1.6-windows-x64.zip",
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
            good_sha = build_stage_bundle(good_in, "v0.1.8", {"windshare-cli-v0.1.8-linux-x64.tar.gz": b"good"})
            self.assertEqual(run_engine("install", downloads, good_stage, 3, "v0.1.8", str(good_in), good_sha).returncode, 0)

            bad_in = root / "in-bad"
            bad_stage = root / "stage-bad"
            bad_stage.mkdir()
            bad_sha = build_stage_bundle(bad_in, "v0.1.9", {"windshare-cli-v0.1.9-linux-x64.tar.gz": b"expected"})
            (bad_in / "windshare-cli-v0.1.9-linux-x64.tar.gz").write_bytes(b"corrupted")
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
            (downloads / "v0.1.8/windshare-cli-v0.1.8-linux-x64.tar.gz").write_bytes(b"tampered")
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
            sums_sha = build_stage_bundle(real_stage_in, "v0.1.9", {"windshare-cli-v0.1.9-linux-x64.tar.gz": b"ok"})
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
            asset_name = "windshare-cli-v0.1.9-linux-x64.tar.gz"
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
            asset_name = "windshare-cli-v0.1.9-linux-x64.tar.gz"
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
                    "windshare-cli-v0.1.9-linux-x64.tar.gz": b"0123456789abcdef",
                    "windshare-cli-v0.1.9-darwin-arm64.tar.gz": b"fedcba9876543210",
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
                    "windshare-cli-v0.1.9-linux-x64.tar.gz": b"a",
                    "windshare-cli-v0.1.9-darwin-arm64.tar.gz": b"b",
                },
            )
            stage_many = root / "stage-many"
            stage_many.mkdir()
            many_err = io.StringIO()
            with contextlib.redirect_stderr(many_err), self.assertRaises(SystemExit) as many_exc:
                ns["main"](["install", str(downloads), str(stage_many), "3", "v0.1.9", str(many_in), many_sha])
            self.assertEqual(many_exc.exception.code, 1)
            self.assertIn("Too many client download entries", many_err.getvalue())

    def _prepare_shell_installer(self, work: Path, root: Path, *, lock_wait_secs: int = 1) -> tuple[Path, dict[str, str]]:
        script_text = INSTALL_SCRIPT.read_text(encoding="utf-8")
        self.assertNotIn("/run/lock/", script_text)
        self.assertIn('readonly lock_dir="$root/.locks"', script_text)
        self.assertIn("readonly lock_wait_secs=60", script_text)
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
        script_copy = work / "install-downloads.sh"
        script_copy.write_text(rewritten, encoding="utf-8")

        mock_bin = work / "bin"
        mock_bin.mkdir(exist_ok=True)
        id_stub = mock_bin / "id"
        id_stub.write_text("#!/usr/bin/env bash\n[[ $1 == -u ]] && echo 0\n", encoding="utf-8")
        id_stub.chmod(0o755)

        env = os.environ.copy()
        env["PATH"] = f"{mock_bin}:{env.get('PATH', '')}"
        return script_copy, env

    def test_shell_wrapper_enforces_private_lock_perms_inode_and_bounded_busy_exits(self):
        if sys.platform != "linux" and (shutil.which("bash") is None or shutil.which("flock") is None):
            self.skipTest("bash and flock are required for shell wrapper lock tests")

        with tempfile.TemporaryDirectory() as tmp:
            work = Path(tmp)
            root = work / "srv"
            script_copy, env = self._prepare_shell_installer(work, root)

            incoming_18 = work / "in-v0.1.8"
            sums_18 = build_stage_bundle(
                incoming_18,
                "v0.1.8",
                {"windshare-cli-v0.1.8-linux-x64.tar.gz": b"bin-018"},
            )
            incoming_19 = work / "in-v0.1.9"
            sums_19 = build_stage_bundle(
                incoming_19,
                "v0.1.9",
                {"windshare-cli-v0.1.9-linux-x64.tar.gz": b"bin-019"},
            )

            res1 = subprocess.run(
                ["bash", str(script_copy), "install", "v0.1.8", str(incoming_18), sums_18],
                env=env,
                check=False,
                capture_output=True,
                text=True,
                timeout=15,
            )
            self.assertEqual(res1.returncode, 0, res1.stderr)
            self.assertIn("event=downloads_installed version=v0.1.8", res1.stdout)

            lock_dir = root / ".locks"
            lock_file = lock_dir / "downloads.lock"
            self.assertEqual(stat.S_IMODE(root.stat().st_mode), 0o755)
            self.assertEqual(stat.S_IMODE(lock_dir.stat().st_mode), 0o700)
            self.assertEqual(stat.S_IMODE(lock_file.stat().st_mode), 0o600)
            self.assertEqual(stat.S_IMODE((root / "downloads/latest").stat().st_mode), 0o644)
            self.assertEqual(stat.S_IMODE((root / "downloads/manifest.json").stat().st_mode), 0o644)
            self.assertEqual(
                stat.S_IMODE((root / "downloads/v0.1.8/windshare-cli-v0.1.8-linux-x64.tar.gz").stat().st_mode),
                0o644,
            )

            lock_ino = lock_file.stat().st_ino
            res_act = subprocess.run(
                ["bash", str(script_copy), "activate", "v0.1.8"],
                env=env,
                check=False,
                capture_output=True,
                text=True,
                timeout=15,
            )
            self.assertEqual(res_act.returncode, 0, res_act.stderr)
            self.assertEqual(lock_file.stat().st_ino, lock_ino)

            # Contended lock returns EX_TEMPFAIL (75) without mutating live pointers or leaving staging dirs.
            lock_fd = os.open(lock_file, os.O_RDWR | os.O_CLOEXEC)
            try:
                fcntl.flock(lock_fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
                busy = subprocess.run(
                    ["bash", str(script_copy), "install", "v0.1.9", str(incoming_19), sums_19],
                    env=env,
                    check=False,
                    capture_output=True,
                    text=True,
                    timeout=15,
                )
            finally:
                os.close(lock_fd)
            self.assertEqual(busy.returncode, 75, busy.stderr)
            self.assertIn("event=downloads_lock_busy", busy.stderr)
            self.assertEqual((root / "downloads/latest").read_text(encoding="utf-8"), "v0.1.8\n")
            self.assertFalse((root / "downloads/v0.1.9").exists())
            self.assertEqual(list(root.glob(".downloads-stage.*")), [])

            # Symlinks at the lock file or lock directory fail closed.
            target_file = work / "target-lock"
            target_file.write_text("", encoding="utf-8")
            lock_file.unlink()
            os.symlink(target_file, lock_file)
            sym_file_res = subprocess.run(
                ["bash", str(script_copy), "activate", "v0.1.8"],
                env=env,
                check=False,
                capture_output=True,
                text=True,
                timeout=15,
            )
            self.assertEqual(sym_file_res.returncode, 1)
            self.assertIn("lock file must not be a symlink", sym_file_res.stderr)

            shutil.rmtree(lock_dir)
            target_dir = work / "target-lock-dir"
            target_dir.mkdir()
            os.symlink(target_dir, lock_dir)
            sym_dir_res = subprocess.run(
                ["bash", str(script_copy), "activate", "v0.1.8"],
                env=env,
                check=False,
                capture_output=True,
                text=True,
                timeout=15,
            )
            self.assertEqual(sym_dir_res.returncode, 1)
            self.assertIn("lock directory must not be a symlink", sym_dir_res.stderr)

    def test_shell_wrapper_isolates_python_while_preserving_relative_stage_dir(self):
        if sys.platform != "linux" and (shutil.which("bash") is None or shutil.which("flock") is None):
            self.skipTest("bash and flock are required for shell wrapper isolation tests")

        with tempfile.TemporaryDirectory() as tmp:
            work = Path(tmp)
            root = work / "srv"
            script_copy, env = self._prepare_shell_installer(work, root)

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
                for module_name in ("contextlib.py", "pathlib.py"):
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

            rel_stage = decoy_cwd / "incoming-rel"
            sums_sha = build_stage_bundle(
                rel_stage,
                "v0.1.8",
                {"windshare-cli-v0.1.8-linux-x64.tar.gz": b"bin-isolated"},
            )

            res_install = subprocess.run(
                ["bash", str(script_copy), "install", "v0.1.8", "./incoming-rel", sums_sha],
                cwd=decoy_cwd,
                env=env,
                check=False,
                capture_output=True,
                text=True,
                timeout=15,
            )
            self.assertEqual(res_install.returncode, 0, res_install.stderr)
            self.assertFalse(sentinel.exists())
            self.assertIn("event=downloads_installed version=v0.1.8", res_install.stdout)
            self.assertEqual((root / "downloads/latest").read_text(encoding="utf-8"), "v0.1.8\n")

            res_activate = subprocess.run(
                ["bash", str(script_copy), "activate", "v0.1.8"],
                cwd=decoy_cwd,
                env=env,
                check=False,
                capture_output=True,
                text=True,
                timeout=15,
            )
            self.assertEqual(res_activate.returncode, 0, res_activate.stderr)
            self.assertFalse(sentinel.exists())
            self.assertIn("event=downloads_activated version=v0.1.8", res_activate.stdout)

    def test_shell_wrapper_validates_cli_before_lock_and_filesystem_side_effects(self):
        if sys.platform != "linux" and (shutil.which("bash") is None or shutil.which("flock") is None):
            self.skipTest("bash and flock are required for shell wrapper validation tests")

        with tempfile.TemporaryDirectory() as tmp:
            work = Path(tmp)
            root = work / "srv-untouched"
            script_copy, env = self._prepare_shell_installer(work, root, lock_wait_secs=60)
            valid_sha = "a" * 64

            invalid_cases = [
                ([], "usage: windshare-install-downloads"),
                (["--help"], "Unknown command: --help"),
                (["rollback", "v0.1.8"], "Unknown command: rollback"),
                (["install"], "install requires <vX.Y.Z> <stage_dir> <sums_sha256>"),
                (["install", "v0.1.8", "/tmp/stage"], "install requires <vX.Y.Z> <stage_dir> <sums_sha256>"),
                (["install", "0.1.8", "/tmp/stage", valid_sha], "Invalid release version: 0.1.8"),
                (["install", "v01.0.0", "/tmp/stage", valid_sha], "Invalid release version: v01.0.0"),
                (["install", "v0.1.8\n", "/tmp/stage", valid_sha], "Invalid release version"),
                (["install", "v0.1.8", "", valid_sha], "Staging directory must not be empty"),
                (["install", "v0.1.8", "/tmp/stage", "A" * 64], "Invalid SHA256SUMS digest"),
                (["install", "v0.1.8", "/tmp/stage", "deadbeef"], "Invalid SHA256SUMS digest"),
                (["install", "v0.1.8", "/tmp/stage", f"{valid_sha}\n"], "Invalid SHA256SUMS digest"),
                (["activate"], "activate requires <vX.Y.Z>"),
                (["activate", "v0.1.8", "extra"], "activate requires <vX.Y.Z>"),
                (["activate", "0.1.8"], "Invalid release version: 0.1.8"),
                (["activate", "v0.1.8\n"], "Invalid release version"),
            ]

            for cli_args, expected_err in invalid_cases:
                res = subprocess.run(
                    ["bash", str(script_copy), *cli_args],
                    env=env,
                    check=False,
                    capture_output=True,
                    text=True,
                    timeout=5,
                )
                self.assertEqual(res.returncode, 2, (cli_args, res.stderr))
                self.assertIn(expected_err, res.stderr, cli_args)
                self.assertFalse(root.exists(), f"CLI error mutated root for {cli_args!r}")

            # Even when the 60s exclusive lock is held, invalid CLI calls must fail fast without waiting.
            lock_dir = root / ".locks"
            lock_dir.mkdir(parents=True, mode=0o700)
            lock_file = lock_dir / "downloads.lock"
            lock_fd = os.open(lock_file, os.O_CREAT | os.O_RDWR | os.O_CLOEXEC, 0o600)
            try:
                fcntl.flock(lock_fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
                for cli_args, expected_err in [
                    ([], "usage: windshare-install-downloads"),
                    (["--help"], "Unknown command: --help"),
                    (["install", "0.1.8", "/tmp/stage", valid_sha], "Invalid release version: 0.1.8"),
                    (["activate", "v0.1.8", "extra"], "activate requires <vX.Y.Z>"),
                ]:
                    res = subprocess.run(
                        ["bash", str(script_copy), *cli_args],
                        env=env,
                        check=False,
                        capture_output=True,
                        text=True,
                        timeout=5,
                    )
                    self.assertEqual(res.returncode, 2, (cli_args, res.stderr))
                    self.assertIn(expected_err, res.stderr, cli_args)
                    self.assertNotIn("event=downloads_lock_busy", res.stderr)
                    self.assertEqual(list(root.glob(".downloads-stage.*")), [])
            finally:
                os.close(lock_fd)

            # Non-root callers still get usage errors for bad syntax and a root error for valid syntax without mutating root.
            nonroot_work = work / "nonroot-work"
            nonroot_work.mkdir()
            nonroot_root = work / "srv-nonroot"
            nonroot_script, nonroot_env = self._prepare_shell_installer(nonroot_work, nonroot_root, lock_wait_secs=60)
            nonroot_bin = nonroot_work / "nonroot-bin"
            nonroot_bin.mkdir()
            id_stub = nonroot_bin / "id"
            id_stub.write_text("#!/usr/bin/env bash\n[[ $1 == -u ]] && echo 1000\n", encoding="utf-8")
            id_stub.chmod(0o755)
            nonroot_env["PATH"] = f"{nonroot_bin}:{os.environ.get('PATH', '')}"

            bad_nonroot = subprocess.run(
                ["bash", str(nonroot_script), "--help"],
                env=nonroot_env,
                check=False,
                capture_output=True,
                text=True,
                timeout=5,
            )
            self.assertEqual(bad_nonroot.returncode, 2, bad_nonroot.stderr)
            self.assertIn("Unknown command: --help", bad_nonroot.stderr)
            self.assertFalse(nonroot_root.exists())

            for valid_args in [
                ["activate", "v0.1.8"],
                ["install", "v0.1.8", "/tmp/stage", valid_sha],
            ]:
                good_nonroot = subprocess.run(
                    ["bash", str(nonroot_script), *valid_args],
                    env=nonroot_env,
                    check=False,
                    capture_output=True,
                    text=True,
                    timeout=5,
                )
                self.assertEqual(good_nonroot.returncode, 2, (valid_args, good_nonroot.stderr))
                self.assertIn("root privileges required", good_nonroot.stderr)
                self.assertFalse(nonroot_root.exists())

    def test_engine_rejects_empty_stage_dir_and_trailing_newline_arguments(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            downloads = root / "downloads"
            downloads.mkdir()
            incoming = root / "incoming"
            incoming.mkdir()
            stage = root / "stage"
            stage.mkdir()
            valid_sha = "a" * 64

            cases = [
                (("install", "v0.1.8", "", valid_sha), "Staging directory must not be empty"),
                (("install", "v0.1.8\n", str(incoming), valid_sha), "Invalid release version"),
                (("install", "v0.1.8", str(incoming), f"{valid_sha}\n"), "Invalid SHA256SUMS digest"),
                (("activate", "v0.1.8\n"), "Invalid release version"),
            ]
            for args, expected_err in cases:
                mode, *extra = args
                res = run_engine(mode, downloads, stage, 3, *extra)
                self.assertEqual(res.returncode, 2, (args, res.stderr))
                self.assertIn(expected_err, res.stderr, args)

    def test_resolves_invoking_credentials_for_sudo_setuid_and_direct_root(self):
        ns = load_module_namespace()
        resolve = ns["resolve_invoking_credentials"]
        creds_cls = ns["InvokingCredentials"]

        class FakePasswd:
            def __init__(self, pw_name: str, pw_gid: int):
                self.pw_name = pw_name
                self.pw_gid = pw_gid

        passwd_map = {1001: FakePasswd("deploy", 1001)}

        def fake_lookup(uid: int):
            if uid not in passwd_map:
                raise KeyError(uid)
            return passwd_map[uid]

        # Non-root execution (e.g. unit tests) and direct root runs do not switch credentials.
        self.assertIsNone(resolve(euid=1001, ruid=1001, rgid=1001, env={"SUDO_UID": "1001"}, lookup_passwd=fake_lookup))
        self.assertIsNone(resolve(euid=0, ruid=0, rgid=0, env={}, lookup_passwd=fake_lookup))
        self.assertIsNone(resolve(euid=0, ruid=0, rgid=0, env={"SUDO_UID": "0", "SUDO_GID": "0"}, lookup_passwd=fake_lookup))

        # Sudo invocation from an unprivileged user resolves UID, GID, and passwd username.
        self.assertEqual(
            resolve(euid=0, ruid=0, rgid=0, env={"SUDO_UID": "1001", "SUDO_GID": "1002"}, lookup_passwd=fake_lookup),
            creds_cls(uid=1001, gid=1002, username="deploy"),
        )
        # Missing SUDO_GID falls back to the user's passwd primary GID.
        self.assertEqual(
            resolve(euid=0, ruid=0, rgid=0, env={"SUDO_UID": "1001"}, lookup_passwd=fake_lookup),
            creds_cls(uid=1001, gid=1001, username="deploy"),
        )
        # Numeric UID without a passwd entry still works when SUDO_GID is present.
        self.assertEqual(
            resolve(euid=0, ruid=0, rgid=0, env={"SUDO_UID": "2002", "SUDO_GID": "2002"}, lookup_passwd=fake_lookup),
            creds_cls(uid=2002, gid=2002, username=None),
        )
        # Setuid non-root caller without SUDO_UID drops to ruid/rgid.
        self.assertEqual(
            resolve(euid=0, ruid=1001, rgid=1005, env={}, lookup_passwd=fake_lookup),
            creds_cls(uid=1001, gid=1005, username="deploy"),
        )

        # Malformed or unresolvable sudo identity fails closed with exit code 2.
        for bad_env in [
            {"SUDO_UID": ""},
            {"SUDO_UID": "-1"},
            {"SUDO_UID": "deploy"},
            {"SUDO_UID": "1001", "SUDO_GID": ""},
            {"SUDO_UID": "1001", "SUDO_GID": "wheel"},
            {"SUDO_UID": "2002"},
        ]:
            err = io.StringIO()
            with contextlib.redirect_stderr(err), self.assertRaises(SystemExit) as exc:
                resolve(euid=0, ruid=0, rgid=0, env=bad_env, lookup_passwd=fake_lookup)
            self.assertEqual(exc.exception.code, 2, bad_env)

    def test_as_invoking_user_drops_and_restores_credentials_in_safe_order(self):
        ns = load_module_namespace()
        as_invoking_user = ns["as_invoking_user"]
        creds_cls = ns["InvokingCredentials"]

        events: list[tuple] = []
        ops = {
            "geteuid": lambda: 0,
            "getegid": lambda: 0,
            "getgroups": lambda: [0],
            "initgroups": lambda name, gid: events.append(("initgroups", name, gid)),
            "setgroups": lambda groups: events.append(("setgroups", list(groups))),
            "setegid": lambda gid: events.append(("setegid", gid)),
            "seteuid": lambda uid: events.append(("seteuid", uid)),
        }

        # None credentials perform no syscalls.
        with as_invoking_user(None, **ops):
            events.append(("body",))
        self.assertEqual(events, [("body",)])

        # Named user uses initgroups -> setegid -> seteuid, then restores seteuid -> setegid -> setgroups.
        events.clear()
        with as_invoking_user(creds_cls(1001, 1002, "deploy"), **ops):
            events.append(("body",))
        self.assertEqual(
            events,
            [
                ("initgroups", "deploy", 1002),
                ("setegid", 1002),
                ("seteuid", 1001),
                ("body",),
                ("seteuid", 0),
                ("setegid", 0),
                ("setgroups", [0]),
            ],
        )

        # Numeric-only user uses setgroups([gid]) and still restores cleanly when body raises.
        events.clear()
        with self.assertRaises(SystemExit):
            with as_invoking_user(creds_cls(2002, 2003, None), **ops):
                events.append(("body",))
                raise SystemExit(1)
        self.assertEqual(
            events,
            [
                ("setgroups", [2003]),
                ("setegid", 2003),
                ("seteuid", 2002),
                ("body",),
                ("seteuid", 0),
                ("setegid", 0),
                ("setgroups", [0]),
            ],
        )

    def test_run_install_drops_privileges_for_stage_reads_only_and_keeps_activate_root(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            downloads = root / "downloads"
            downloads.mkdir()
            incoming = root / "incoming"
            stage = root / "stage"
            stage.mkdir()
            sums_sha = build_stage_bundle(
                incoming,
                "v0.2.0",
                {
                    "windshare-cli-v0.2.0-linux-x64.tar.gz": b"linux-bin",
                    "windshare-desktop-v0.2.0-windows-x64.msi": b"win-msi",
                },
            )

            ns = load_module_namespace()
            creds_cls = ns["InvokingCredentials"]
            active_identity = ["root"]
            recorded_opens: list[tuple[str, str]] = []

            @contextlib.contextmanager
            def tracking_as_invoking_user(creds):
                if creds is None:
                    yield
                    return
                previous = active_identity[0]
                active_identity[0] = f"uid:{creds.uid}"
                try:
                    yield
                finally:
                    active_identity[0] = previous

            orig_open_dir = ns["open_directory_no_follow"]
            orig_open_file = ns["open_regular_stream_in_dir"]
            orig_publish = ns["publish_version_dir"]

            def wrapped_open_dir(path, label, *, error_code=1):
                recorded_opens.append((f"dir:{label}", active_identity[0]))
                return orig_open_dir(path, label, error_code=error_code)

            def wrapped_open_file(dir_fd, filename, label):
                recorded_opens.append((f"file:{filename}", active_identity[0]))
                return orig_open_file(dir_fd, filename, label)

            def wrapped_publish(staged_version, target_dir, stage_root):
                recorded_opens.append(("publish", active_identity[0]))
                return orig_publish(staged_version, target_dir, stage_root)

            ns["as_invoking_user"] = tracking_as_invoking_user
            ns["open_directory_no_follow"] = wrapped_open_dir
            ns["open_regular_stream_in_dir"] = wrapped_open_file
            ns["publish_version_dir"] = wrapped_publish

            out = io.StringIO()
            with contextlib.redirect_stdout(out):
                ns["run_install"](
                    downloads,
                    stage,
                    3,
                    ["v0.2.0", str(incoming), sums_sha],
                    invoking_creds=creds_cls(1001, 1001, "deploy"),
                )
            self.assertIn("event=downloads_installed version=v0.2.0 assets=2", out.getvalue())
            self.assertEqual(
                recorded_opens,
                [
                    ("dir:Staging directory", "uid:1001"),
                    ("file:SHA256SUMS", "uid:1001"),
                    ("file:windshare-cli-v0.2.0-linux-x64.tar.gz", "uid:1001"),
                    ("file:windshare-desktop-v0.2.0-windows-x64.msi", "uid:1001"),
                    ("publish", "root"),
                ],
            )
            self.assertEqual(active_identity[0], "root")

            # Retained activation operates on root-owned /srv/windshare/downloads without dropping privileges.
            recorded_opens.clear()
            act_stage = root / "act-stage"
            act_stage.mkdir()
            act_out = io.StringIO()
            with contextlib.redirect_stdout(act_out):
                ns["run_activate"](downloads, act_stage, ["v0.2.0"])
            self.assertIn("event=downloads_activated version=v0.2.0 assets=2", act_out.getvalue())
            self.assertTrue(all(identity == "root" for _, identity in recorded_opens), recorded_opens)


if __name__ == "__main__":
    unittest.main()
