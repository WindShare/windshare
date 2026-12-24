#!/usr/bin/env sh
set -eu

if [ "$#" -ne 1 ]; then
    echo "Usage: sh scripts/deploy/wsrelay/install.sh <public DNS name or IP>" >&2
    exit 2
fi
bundle=$(CDPATH='' cd -- "$(dirname -- "$0")/../../../deploy/wsrelay" && pwd)
instance="$bundle/instance"
mkdir -p "$instance"
# Isolate Python from cwd, PYTHON* env vars, and user site-packages while preserving
# the initial cwd needed above to resolve relative script invocations ($0).
python3 -I - "$1" "$bundle/node.example.json" "$instance" <<'PY'
import ipaddress
import json
import os
from pathlib import Path
import re
import sys

host, template, dest = sys.argv[1:]
RESERVED_TLDS = frozenset({"localhost", "local", "internal", "invalid", "onion", "arpa"})
if host.startswith("[") or host.endswith("]"):
    if not (host.startswith("[") and host.endswith("]")):
        sys.exit("Enter a public DNS name or a global-unicast IP.")
    try:
        ip = ipaddress.ip_address(host[1:-1])
    except ValueError:
        sys.exit("Enter a public DNS name or a global-unicast IP.")
    if ip.version != 6:
        sys.exit("Enter a public DNS name or a global-unicast IP.")
else:
    try:
        ip = ipaddress.ip_address(host)
    except ValueError:
        ip = None

if ip is None:
    host = host.lower()
    if host.endswith("."):
        host = host[:-1]
    label = r"[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?"
    if (
        len(host) > 253
        or not re.fullmatch(rf"{label}(?:\.{label})+", host)
        or host.rsplit(".", 1)[1].isdigit()
        or host.rsplit(".", 1)[1] in RESERVED_TLDS
    ):
        sys.exit("Enter a public DNS name or a global-unicast IP.")
    cert = "domain_cert"
else:
    # Reject IPv6 zone IDs (which can smuggle newlines into .env) and IPv4-mapped
    # IPv6 addresses (rejected by ACME IP certificate issuance).
    if (
        getattr(ip, "scope_id", None) is not None
        or getattr(ip, "ipv4_mapped", None) is not None
        or not ip.is_global
        or ip.is_multicast
        or ip.is_reserved
        or ip.is_link_local
    ):
        sys.exit("The certificate requires a publicly routable IP.")
    host = f"[{ip}]" if ip.version == 6 else str(ip)
    cert = "ip_cert"

path = Path(dest) / "node.json"
endpoint = f"wss://{host}/v2/ws"
if path.exists():
    existing = json.loads(path.read_text())
    if existing.get("endpoint") != endpoint:
        sys.exit(f"{path} belongs to another endpoint.")
    for field in ("database", "identity_file"):
        value = existing.get(field)
        if not isinstance(value, str) or not value.startswith("/"):
            sys.exit(f"{path} must set an absolute container path for {field} (for example /state/...).")
else:
    node = json.loads(Path(template).read_text())
    node["endpoint"] = endpoint
    # Keep durable state on the writable /state volume because /config is mounted read-only.
    node["database"] = "/state/relay.sqlite"
    node["identity_file"] = "/state/identity.json"
    with path.open("x") as out:
        json.dump(node, out, indent=2)
        out.write("\n")
# The relay container runs as UID 65532; ensure strict host umasks (0027/0077)
# still permit traversing /config and reading node.json.
os.chmod(dest, 0o755)
os.chmod(path, 0o644)

env_file = Path(dest) / ".env"
sni = host.strip("[]")
env = f"RELAY_HOST={host}\nRELAY_SNI={sni}\nCERT_POLICY={cert}\n"
if env_file.exists():
    if env_file.read_text() != env:
        sys.exit(f"Existing {env_file} differs. Review it before changing hosts.")
else:
    with env_file.open("x") as out:
        out.write(env)
PY
repo_root=$(CDPATH='' cd -- "$bundle/../.." && pwd -P)
build_release=""
build_commit=""
build_dirty=""
if command -v git >/dev/null 2>&1; then
    run_repo_git() (
        # Clear ambient Git overrides that take precedence over -C discovery.
        unset GIT_DIR GIT_WORK_TREE GIT_INDEX_FILE GIT_COMMON_DIR \
            GIT_OBJECT_DIRECTORY GIT_ALTERNATE_OBJECT_DIRECTORIES \
            GIT_CEILING_DIRECTORIES GIT_DISCOVERY_ACROSS_FILESYSTEM \
            GIT_NAMESPACE GIT_PREFIX GIT_SUPER_PREFIX \
            GIT_CONFIG GIT_CONFIG_PARAMETERS GIT_CONFIG_COUNT
        exec git -C "$repo_root" "$@"
    )
    # Require the checkout root itself to be the Git toplevel so extracted source
    # archives nested inside an unrelated Git repo never inherit outer history.
    git_top=$(run_repo_git rev-parse --show-toplevel 2>/dev/null || true)
    if [ -n "$git_top" ] && [ "$(CDPATH='' cd -- "$git_top" 2>/dev/null && pwd -P)" = "$repo_root" ]; then
        head_commit=$(run_repo_git rev-parse --verify HEAD 2>/dev/null || true)
        if printf '%s\n' "$head_commit" | grep -Eq '^[0-9a-f]{40}$'; then
            if status_out=$(run_repo_git status --porcelain=v1 --untracked-files=all -- relay-rust deploy/wsrelay/Dockerfile 2>/dev/null); then
                if [ -n "$status_out" ]; then
                    build_dirty="true"
                else
                    build_dirty="false"
                    build_release=$(run_repo_git tag --points-at HEAD 2>/dev/null | python3 -I -c '
import re, sys
tags = [
    tag for tag in (line.strip() for line in sys.stdin)
    if len(tag) <= 64
    and re.fullmatch(r"v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)", tag)
    and all(int(part) <= (1 << 64) - 1 for part in tag[1:].split("."))
]
if len(tags) == 1:
    print(tags[0])
' || true)
                fi
                if [ -n "$build_release" ]; then
                    build_commit="$head_commit"
                else
                    # Scope untagged builds to the latest commit touching relay build
                    # inputs so unrelated monorepo commits keep Docker cache warm and
                    # avoid restarting a live relay container on rerun.
                    relay_commit=$(run_repo_git log -n 1 --format=%H -- relay-rust deploy/wsrelay/Dockerfile 2>/dev/null || true)
                    if printf '%s\n' "$relay_commit" | grep -Eq '^[0-9a-f]{40}$'; then
                        build_commit="$relay_commit"
                    else
                        build_commit="$head_commit"
                    fi
                fi
            fi
        fi
    fi
fi
compose() { docker compose --env-file "$instance/.env" -f "$bundle/compose.yaml" "$@"; }
(
    export WINDSHARE_BUILD_RELEASE="$build_release"
    export WINDSHARE_BUILD_COMMIT="$build_commit"
    export WINDSHARE_BUILD_DIRTY="$build_dirty"
    # Validate the candidate against the mounted state before replacing a live relay.
    compose build relay
    compose run --rm --no-deps -T relay --check-upgrade /config/node.json
    compose up --no-build -d
)
python3 -I - "$instance/node.json" "$instance/.env" "$bundle/compose.yaml" <<'PY'
import http.client
import json
from pathlib import Path
import subprocess
import sys
import time
from urllib.parse import urlsplit

config_path, env_file, compose_file = sys.argv[1:]
config = json.loads(Path(config_path).read_text())
origin = "https://" + urlsplit(config["endpoint"]).netloc
listener = urlsplit("//" + config["listen"])
deadline = time.monotonic() + 15
while time.monotonic() < deadline:
    conn = http.client.HTTPConnection(listener.hostname, listener.port, timeout=1)
    try:
        conn.request("GET", "/api/session")
        state = json.loads(conn.getresponse().read()).get("error")
    except (OSError, http.client.HTTPException, ValueError):
        time.sleep(0.5)
        continue
    finally:
        conn.close()
    if state == "login_required":
        print(f"Admin console: {origin}")
        break
    if state == "uninitialized":
        # Resolve the live container only after /api/session responds so transient
        # startup restarts cannot produce an empty container ID or traceback.
        ps = subprocess.run(
            ["docker", "compose", "--env-file", env_file, "-f", compose_file, "ps", "-q", "relay"],
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
        )
        containers = ps.stdout.strip().splitlines()
        if ps.returncode != 0 or not containers:
            detail = ps.stderr.strip()
            suffix = f" ({detail})" if detail else ""
            sys.exit(f"Could not inspect the relay container for {listener.netloc}.{suffix}")
        # Capture stderr so wsrelay's JSON traces do not pollute terminal output,
        # while still surfacing Docker errors if log retrieval fails.
        logs = subprocess.run(
            ["docker", "logs", containers[0]],
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
        )
        if logs.returncode != 0:
            detail = logs.stderr.strip()
            suffix = f" ({detail})" if detail else ""
            sys.exit(f"Could not read relay container logs.{suffix}")
        for line in reversed(logs.stdout.splitlines()):
            try:
                event = json.loads(line)
            except ValueError:
                continue
            if (
                isinstance(event, dict)
                and event.get("event") == "node_console_setup"
                and isinstance(event.get("url"), str)
                and event["url"].startswith(origin + "/#initialize=")
            ):
                print("Set your admin password:", event["url"])
                sys.exit(0)
        sys.exit("The relay needs initialization. Restart the relay and open the setup URL in its logs.")
    sys.exit(f"Unexpected admin session response from {listener.netloc}.")
else:
    sys.exit(f"The relay did not become ready on {listener.netloc}. Check the relay container logs.")
PY
