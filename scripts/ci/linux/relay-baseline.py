"""Verify packaged Linux wsrelay archives across two boots (baseline x86-64 QEMU or native arm64)."""
import argparse
import asyncio
import json
import os
from pathlib import Path
import tarfile
import tempfile


async def boot(binary, config, expected_build, arch):
    if arch == "amd64":
        command = ["qemu-x86_64", "-cpu", "qemu64", str(binary), "--config", str(config)]
    elif arch == "arm64":
        command = [str(binary), "--config", str(config)]
    else:
        raise ValueError(f"unsupported relay verification arch: {arch!r}")

    process = await asyncio.create_subprocess_exec(
        *command,
        stdout=asyncio.subprocess.PIPE,
        env={**os.environ, "TOKIO_WORKER_THREADS": "2"},
    )
    try:
        async with asyncio.timeout(30):
            async for line in process.stdout:
                event = json.loads(line)
                if event.get("event") == "listening":
                    if event.get("build") != expected_build:
                        raise RuntimeError(
                            f"relay build mismatch: got {event.get('build')!r}, want {expected_build!r}"
                        )
                    break
            else:
                raise RuntimeError(f"relay exited before readiness ({await process.wait()})")
            process.terminate()
            if await process.wait() != 0:
                raise RuntimeError(f"relay shutdown failed ({process.returncode})")
    finally:
        if process.returncode is None:
            process.kill()
            await process.wait()


async def verify(assets, version, arch):
    with tempfile.TemporaryDirectory() as tmp:
        root = Path(tmp)
        binary = root / "wsrelay"
        archive_path = assets / f"wsrelay-{version}-linux-{arch}.tar.gz"
        binary_member = f"wsrelay-{version}/wsrelay"
        version_member = f"wsrelay-{version}/VERSION"
        with tarfile.open(archive_path, "r:gz") as release:
            extracted_binary = release.extractfile(binary_member)
            if extracted_binary is None:
                raise RuntimeError(f"{archive_path} is missing {binary_member}")
            binary.write_bytes(extracted_binary.read())

            extracted_version = release.extractfile(version_member)
            if extracted_version is None:
                raise RuntimeError(f"{archive_path} is missing {version_member}")
            version_lines = [
                line.strip()
                for line in extracted_version.read().decode("utf-8").splitlines()
                if line.strip()
            ]
        if len(version_lines) != 2 or version_lines[0] != version:
            raise RuntimeError(f"unexpected VERSION contents: {version_lines!r}")
        expected_build = {"release": version_lines[0], "commit": version_lines[1]}
        binary.chmod(0o700)
        config = root / "node.json"
        config.write_text(json.dumps({
            "listen": "127.0.0.1:0", "endpoint": "ws://127.0.0.1/v2/ws",
            "database": "relay.sqlite", "identity_file": "identity.json",
            "stun": {"udp_addresses": [], "admin_address": None},
            "node": {"services": {"relay": True, "stun": False}},
        }), encoding="utf-8")
        await boot(binary, config, expected_build, arch)
        # Opening an existing SQLite B-tree executes code skipped by --help and first startup.
        await boot(binary, config, expected_build, arch)


def main():
    parser = argparse.ArgumentParser(description="Verify packaged Linux wsrelay archive across restarts.")
    parser.add_argument("assets", type=Path, help="directory containing packaged wsrelay tar.gz")
    parser.add_argument("version", help="release version (vX.Y.Z)")
    parser.add_argument("--arch", choices=("amd64", "arm64"), default="amd64", help="Linux CPU architecture")
    args = parser.parse_args()
    asyncio.run(verify(args.assets, args.version, args.arch))


if __name__ == "__main__":
    main()
