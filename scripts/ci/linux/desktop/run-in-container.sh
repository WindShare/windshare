#!/usr/bin/env bash
# Runs a desktop check or packaging command inside the Ubuntu 22.04 (glibc 2.35)
# ABI baseline container while reusing the host runner's Go, Node.js, and Rust toolchains.
set -euo pipefail

script_dir="$(cd -- "$(dirname -- "$0")" && pwd -P)"
repo_root="$(cd -- "$script_dir/../../../.." && pwd -P)"
dockerfile="$script_dir/build.Dockerfile"
# shellcheck source=image.sh
source "$script_dir/image.sh"

usage() {
  cat >&2 <<'EOF'
usage: scripts/ci/linux/desktop/run-in-container.sh [--clean-room] [--] <command> [args...]

env:
  WINDSHARE_LINUX_DESKTOP_CLEAN_ROOM=1          isolate Go/Cargo caches and target dir per run
  WINDSHARE_LINUX_DESKTOP_DOCKER_HOST_NETWORK=1 use host networking (required for loopback proxies)
  WINDSHARE_LINUX_DESKTOP_NODE_BIN=<path>       override host standalone node binary
  GOPROXY/GOSUMDB/CARGO_SOURCE_*/CARGO_REGISTRIES_* forwarded when explicitly set
EOF
  exit 2
}

clean_room=0
case "${WINDSHARE_LINUX_DESKTOP_CLEAN_ROOM:-}" in
  1|true|TRUE|yes|YES) clean_room=1 ;;
  ""|0|false|FALSE|no|NO) ;;
  *)
    echo "Invalid WINDSHARE_LINUX_DESKTOP_CLEAN_ROOM: ${WINDSHARE_LINUX_DESKTOP_CLEAN_ROOM}" >&2
    exit 2
    ;;
esac

use_host_network="$(resolve_linux_desktop_docker_host_network)"

while (( $# > 0 )); do
  case "$1" in
    --clean-room)
      clean_room=1
      shift
      ;;
    --)
      shift
      break
      ;;
    -h|--help)
      usage
      ;;
    -*)
      echo "Unknown option: $1" >&2
      usage
      ;;
    *)
      break
      ;;
  esac
done

if (( $# < 1 )); then
  usage
fi

if [[ "$(uname -s)" != "Linux" ]]; then
  echo "scripts/ci/linux/desktop/run-in-container.sh requires a Linux host (got: $(uname -s))" >&2
  exit 1
fi

case "$(uname -m)" in
  x86_64|amd64) docker_arch="amd64" ;;
  aarch64|arm64) docker_arch="arm64" ;;
  *)
    echo "Unsupported Linux host architecture for desktop container build: $(uname -m)" >&2
    exit 1
    ;;
esac

# Validate host toolchains before building or pulling the container image so missing
# local prerequisites fail immediately instead of after a cold Docker build.
go_root="$(go env GOROOT 2>/dev/null || true)"
if [[ -z "$go_root" || ! -x "$go_root/bin/go" ]]; then
  echo "Could not resolve host GOROOT with a go executable" >&2
  exit 1
fi
go_root="$(cd -- "$go_root" && pwd -P)"

# Query process.execPath so version-manager shims (volta, mise, asdf, fnm, nvm) resolve to the
# real standalone Node.js binary rather than a shim script that expects host HOME paths.
if [[ -n "${WINDSHARE_LINUX_DESKTOP_NODE_BIN:-}" ]]; then
  node_bin="$(readlink -f -- "$WINDSHARE_LINUX_DESKTOP_NODE_BIN" 2>/dev/null || true)"
else
  node_exec="$(node -p 'process.execPath' 2>/dev/null || true)"
  node_bin=""
  if [[ -n "$node_exec" ]]; then
    node_bin="$(readlink -f -- "$node_exec" 2>/dev/null || true)"
  fi
fi
if [[ -z "$node_bin" || ! -x "$node_bin" ]]; then
  echo "Could not resolve host node executable (set WINDSHARE_LINUX_DESKTOP_NODE_BIN if needed)" >&2
  exit 1
fi

rustup_home="$(rustup show home 2>/dev/null || true)"
if [[ -z "$rustup_home" || ! -d "$rustup_home" ]]; then
  echo "Could not resolve host RUSTUP_HOME ($rustup_home)" >&2
  exit 1
fi
rustup_home="$(cd -- "$rustup_home" && pwd -P)"

# Resolve the official glibc-2.17-compatible stable toolchain binaries inside RUSTUP_HOME directly,
# avoiding any dependency on the host rustup executable's shared libraries or glibc version.
stable_cargo_host="$(rustup +stable which cargo 2>/dev/null || true)"
if [[ -z "$stable_cargo_host" || ! -x "$stable_cargo_host" ]]; then
  echo "Could not resolve rustup stable toolchain (install with: rustup toolchain install stable)" >&2
  exit 1
fi
stable_bin_host="$(cd -- "$(dirname -- "$stable_cargo_host")" && pwd -P)"
if [[ "$stable_bin_host" != "$rustup_home/"* ]]; then
  echo "Expected rustup stable toolchain inside RUSTUP_HOME ($rustup_home), got: $stable_bin_host" >&2
  exit 1
fi
stable_bin_container="/opt/toolchain/rustup/${stable_bin_host#"$rustup_home/"}"

image_tag="$(linux_desktop_build_image_tag "$docker_arch" "$dockerfile")"
ensure_linux_desktop_build_image "$image_tag" "$docker_arch" "$dockerfile"

# Keep host ownership on mounted directories and isolate container HOME under /tmp.
container_tmp="$(mktemp -d "${RUNNER_TEMP:-/tmp}/windshare-linux-desktop-container.XXXXXXXX")"
cleanup() {
  # Go marks downloaded GOMODCACHE directories 0555; make them writable before removal.
  chmod -R u+w -- "$container_tmp" 2>/dev/null || true
  rm -rf -- "$container_tmp"
}
trap cleanup EXIT
mkdir -p -- "$container_tmp/home" "$container_tmp/tmp" "$container_tmp/bin"

# Dispatch `rustup run stable <cmd>` directly onto the mounted stable toolchain without running
# the host rustup binary (which may link host-only libraries on Arch/Fedora/newer distros).
cat > "$container_tmp/bin/rustup" <<'EOF'
#!/bin/sh
set -eu
if [ "${1:-}" = "run" ] && [ "${2:-}" = "stable" ] && [ "$#" -ge 3 ]; then
  shift 2
  exec "$@"
fi
echo "Container rustup shim only supports 'rustup run stable <command> ...' (got: $*)" >&2
exit 2
EOF
chmod 0755 "$container_tmp/bin/rustup"

# Mount only the resolved node binary and rustup toolchain so host /usr/bin tools never
# shadow the Ubuntu 22.04 compiler, linker, or dpkg-shlibdeps inside the container.
docker_args=(
  run --rm
  --platform "linux/${docker_arch}"
  --user "$(id -u):$(id -g)"
  -v "$repo_root:/work"
  -w /work
  -v "$go_root:/opt/toolchain/go:ro"
  -v "$node_bin:/opt/toolchain/node/bin/node:ro"
  -v "$rustup_home:/opt/toolchain/rustup:ro"
  -v "$container_tmp/bin/rustup:/opt/toolchain/rustup-bin/rustup:ro"
  -v "$container_tmp/home:/tmp/container-home"
  -v "$container_tmp/tmp:/tmp/container-tmp"
  -e HOME=/tmp/container-home
  -e TMPDIR=/tmp/container-tmp
  -e GOROOT=/opt/toolchain/go
  -e RUSTUP_HOME=/opt/toolchain/rustup
  -e CARGO_HOME=/opt/toolchain/cargo
  -e "PATH=/opt/toolchain/rustup-bin:${stable_bin_container}:/opt/toolchain/go/bin:/opt/toolchain/node/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
  -e GOTOOLCHAIN=local
  -e GOWORK=off
  -e GIT_CONFIG_COUNT=1
  -e GIT_CONFIG_KEY_0=safe.directory
  -e GIT_CONFIG_VALUE_0=*
)

# Clean-room release builds isolate Cargo and Go caches per run and enforce GOENV=off;
# cached CI and local builds reuse the caller's Cargo and Go directories.
if (( clean_room == 1 )); then
  mkdir -p -- "$container_tmp/cargo" "$container_tmp/go-mod" "$container_tmp/go-build"
  docker_args+=(
    -v "$container_tmp/cargo:/opt/toolchain/cargo"
    -v "$container_tmp/go-mod:/opt/toolchain/gomodcache"
    -v "$container_tmp/go-build:/opt/toolchain/gocache"
    -e GOENV=off
    -e GOMODCACHE=/opt/toolchain/gomodcache
    -e GOCACHE=/opt/toolchain/gocache
  )
else
  cargo_home="${CARGO_HOME:-$HOME/.cargo}"
  mkdir -p -- "$cargo_home/registry" "$cargo_home/git"
  cargo_registry="$(cd -- "$cargo_home/registry" && pwd -P)"
  cargo_git="$(cd -- "$cargo_home/git" && pwd -P)"
  # Pre-create mountpoints as the invoking user so Docker never creates root-owned
  # subdirectories that fail unprivileged cleanup on EXIT.
  mkdir -p -- "$container_tmp/cargo/registry" "$container_tmp/cargo/git"
  go_mod_cache="$(go env GOMODCACHE)"
  go_build_cache="$(go env GOCACHE)"
  mkdir -p -- "$go_mod_cache" "$go_build_cache"
  # Mount only Cargo's registry/git caches rather than wholesale CARGO_HOME so host
  # config.toml (e.g. mold/sccache/host target-dir) and host-glibc binaries never leak in.
  docker_args+=(
    -v "$container_tmp/cargo:/opt/toolchain/cargo"
    -v "$cargo_registry:/opt/toolchain/cargo/registry"
    -v "$cargo_git:/opt/toolchain/cargo/git"
    -v "$go_mod_cache:/opt/toolchain/gomodcache"
    -v "$go_build_cache:/opt/toolchain/gocache"
    -e GOMODCACHE=/opt/toolchain/gomodcache
    -e GOCACHE=/opt/toolchain/gocache
  )
  # Forward GOENV only for the sentinel `off`; host file paths are not mounted in the container.
  if [[ "${GOENV:-}" == "off" ]]; then
    docker_args+=(-e GOENV=off)
  else
    if [[ -n "${GOENV:-}" ]]; then
      printf 'event=linux_desktop_container_goenv_skipped reason=host_path_unmounted\n' >&2
    fi
    # Container HOME is isolated under /tmp, so preserve developer `go env -w` proxy/sumdb
    # settings unless the caller already passed explicit environment overrides.
    for go_var in GOPROXY GOSUMDB GONOSUMDB GOPRIVATE; do
      if [[ ! -v "$go_var" ]]; then
        go_val="$(go env "$go_var" 2>/dev/null || true)"
        if [[ -n "$go_val" ]]; then
          docker_args+=(-e "${go_var}=${go_val}")
        fi
      fi
    done
  fi
fi

# Clean-room isolation always overrides any ambient CARGO_TARGET_DIR so release builds
# can never silently reuse or mutate host Cargo artifacts.
if (( clean_room == 1 )); then
  mkdir -p -- "$container_tmp/target"
  docker_args+=(
    -v "$container_tmp/target:/opt/toolchain/target"
    -e CARGO_TARGET_DIR=/opt/toolchain/target
  )
elif [[ -n "${CARGO_TARGET_DIR:-}" ]]; then
  mkdir -p -- "$CARGO_TARGET_DIR"
  resolved_target="$(cd -- "$CARGO_TARGET_DIR" && pwd -P)"
  docker_args+=(
    -v "$resolved_target:/opt/toolchain/target"
    -e CARGO_TARGET_DIR=/opt/toolchain/target
  )
elif [[ -z "${CI:-}" || "${CI,,}" == "false" || "${CI}" == "0" ]]; then
  # Keep local container artifacts separated from native host `desktop/target/{debug,release}`
  # so switching between host and container builds never invalidates Cargo caches.
  docker_args+=(-e CARGO_TARGET_DIR=/work/desktop/target/linux-container)
fi

if [[ -n "${WINDSHARE_DESKTOP_OUT:-}" ]]; then
  mkdir -p -- "$WINDSHARE_DESKTOP_OUT"
  resolved_out="$(cd -- "$WINDSHARE_DESKTOP_OUT" && pwd -P)"
  if [[ "$resolved_out" == "$repo_root" || "$resolved_out" == "$repo_root/"* ]]; then
    rel_out="${resolved_out#"$repo_root"}"
    docker_args+=(-e "WINDSHARE_DESKTOP_OUT=/work${rel_out}")
  else
    docker_args+=(
      -v "$resolved_out:/out"
      -e WINDSHARE_DESKTOP_OUT=/out
    )
  fi
fi

passthrough_vars=(
  CI
  CARGO_BUILD_JOBS
  CARGO_HTTP_CHECK_REVOKE
  CARGO_HTTP_DEBUG
  CARGO_HTTP_MULTIPLEXING
  CARGO_HTTP_TIMEOUT
  CARGO_NET_GIT_FETCH_WITH_CLI
  CARGO_NET_OFFLINE
  CARGO_NET_RETRY
  CARGO_REGISTRY_DEFAULT
  CARGO_TERM_COLOR
  GOPROXY
  GOSUMDB
  GONOSUMDB
  GOPRIVATE
  RUST_BACKTRACE
  RUST_LOG
  WINDSHARE_DESKTOP_ARCHIVE
  WINDSHARE_DESKTOP_CHECKSUM_MANIFEST
  WINDSHARE_INSTALL_CHANNEL
  WINDSHARE_PACKAGE_VERSION
  WINDSHARE_RELEASE_VERSION
  WINDSHARE_SUPERSHARE_ORIGIN
)
for var_name in "${passthrough_vars[@]}"; do
  if [[ -v "$var_name" ]]; then
    docker_args+=(-e "${var_name}=${!var_name}")
  fi
done
# Forward explicit Cargo mirror/registry source settings (excluding host paths such as
# *_DIRECTORY, *_CAINFO, or host linker/wrapper variables) because host config.toml is not mounted.
while IFS= read -r var_name; do
  case "$var_name" in
    CARGO_SOURCE_*_REPLACE_WITH|CARGO_SOURCE_*_REGISTRY|CARGO_REGISTRIES_*_INDEX|CARGO_REGISTRIES_*_PROTOCOL)
      if [[ "$var_name" =~ ^[A-Za-z_][A-Za-z0-9_]*$ && -n "${!var_name}" ]]; then
        docker_args+=(-e "${var_name}=${!var_name}")
      fi
      ;;
  esac
done < <(compgen -e | LC_ALL=C sort)
if [[ -v CARGO_HTTP_PROXY && -n "$CARGO_HTTP_PROXY" ]]; then
  if (( use_host_network == 0 )) && is_loopback_proxy_url "$CARGO_HTTP_PROXY"; then
    printf 'event=linux_desktop_container_proxy_skipped var=CARGO_HTTP_PROXY reason=loopback_unreachable_in_bridge hint="set WINDSHARE_LINUX_DESKTOP_DOCKER_HOST_NETWORK=1 to use host loopback proxy"\n' >&2
  else
    docker_args+=(-e "CARGO_HTTP_PROXY=${CARGO_HTTP_PROXY}")
  fi
fi
append_docker_network_args docker_args
append_docker_proxy_args -e docker_args

printf 'event=linux_desktop_container_exec image=%s arch=%s clean_room=%d host_network=%d command=%s\n' \
  "$image_tag" "$docker_arch" "$clean_room" "$use_host_network" "$1"
docker "${docker_args[@]}" "$image_tag" bash -euo pipefail -c '
  if ! node --version >/dev/null 2>&1; then
    echo "Host node binary cannot execute inside Ubuntu 22.04 container (likely dynamically linked against newer host libraries). Use an official Node.js 24 tarball (e.g. via nvm/fnm/mise) or set WINDSHARE_LINUX_DESKTOP_NODE_BIN." >&2
    exit 1
  fi
  if ! go version >/dev/null 2>&1 || [[ ! -f /opt/toolchain/go/src/go.mod ]]; then
    echo "Host go installation cannot execute inside Ubuntu 22.04 container (likely dynamically linked against newer host glibc or using distro symlinks outside GOROOT). Use an official Go tarball." >&2
    exit 1
  fi
  exec "$@"
' _ "$@"
