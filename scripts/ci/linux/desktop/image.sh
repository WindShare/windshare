#!/usr/bin/env bash
# Shared Docker image resolution, host-network opt-in, and safe proxy
# passthrough helpers for Linux desktop container builds and smoke checks.

is_loopback_proxy_url() {
  local raw="${1:-}"
  local authority="$raw"
  authority="${authority#*://}"
  authority="${authority%%/*}"
  authority="${authority##*@}"
  local host="$authority"
  if [[ "$host" == \[*\]* ]]; then
    host="${host#\[}"
    host="${host%%\]*}"
  elif [[ "$host" != *:*:* ]]; then
    host="${host%%:*}"
  fi
  host="${host,,}"
  case "$host" in
    localhost|127.*|::1|0:0:0:0:0:0:0:1|0.0.0.0) return 0 ;;
    *) return 1 ;;
  esac
}

# Validate WINDSHARE_LINUX_DESKTOP_DOCKER_HOST_NETWORK explicitly and print 1 or 0
# so invalid values fail fast under `set -e` instead of being masked by `if`.
resolve_linux_desktop_docker_host_network() {
  case "${WINDSHARE_LINUX_DESKTOP_DOCKER_HOST_NETWORK:-}" in
    1|true|TRUE|yes|YES) printf '1\n' ;;
    ""|0|false|FALSE|no|NO) printf '0\n' ;;
    *)
      echo "Invalid WINDSHARE_LINUX_DESKTOP_DOCKER_HOST_NETWORK: ${WINDSHARE_LINUX_DESKTOP_DOCKER_HOST_NETWORK}" >&2
      return 2
      ;;
  esac
}

# Opt into host networking only when explicitly requested so default bridge
# isolation stays intact and both `docker build` and `docker run` stay compatible.
append_docker_network_args() {
  local -n _network_out="$1"
  local use_host_network
  use_host_network="$(resolve_linux_desktop_docker_host_network)" || return $?
  if (( use_host_network == 1 )); then
    _network_out+=(--network=host)
  fi
}

# Forward proxy variables to containers. Skip host loopback proxies in default
# bridge networking where container loopback cannot reach the host, unless the
# caller explicitly opted into host networking.
append_docker_proxy_args() {
  local flag="$1"
  local -n _proxy_out="$2"
  local use_host_network
  use_host_network="$(resolve_linux_desktop_docker_host_network)" || return $?
  local var_name val
  for var_name in HTTP_PROXY HTTPS_PROXY ALL_PROXY http_proxy https_proxy all_proxy; do
    if [[ -v "$var_name" && -n "${!var_name}" ]]; then
      val="${!var_name}"
      if (( use_host_network == 0 )) && is_loopback_proxy_url "$val"; then
        printf 'event=linux_desktop_container_proxy_skipped var=%s reason=loopback_unreachable_in_bridge hint="set WINDSHARE_LINUX_DESKTOP_DOCKER_HOST_NETWORK=1 to use host loopback proxy"\n' "$var_name" >&2
        continue
      fi
      _proxy_out+=("$flag" "${var_name}=${val}")
    fi
  done
  for var_name in NO_PROXY no_proxy; do
    if [[ -v "$var_name" && -n "${!var_name}" ]]; then
      _proxy_out+=("$flag" "${var_name}=${!var_name}")
    fi
  done
}

# Content-hash the Dockerfile into the default tag so edits never silently reuse a stale image.
linux_desktop_build_image_tag() {
  local docker_arch="$1"
  local dockerfile="$2"
  local dockerfile_hash
  dockerfile_hash="$(sha256sum "$dockerfile" | awk '{ print substr($1, 1, 12) }')"
  printf '%s\n' "${WINDSHARE_LINUX_DESKTOP_BUILD_IMAGE:-windshare-linux-desktop-build:${docker_arch}-${dockerfile_hash}}"
}

ensure_linux_desktop_build_image() {
  local image_tag="$1"
  local docker_arch="$2"
  local dockerfile="$3"
  local use_host_network
  use_host_network="$(resolve_linux_desktop_docker_host_network)" || return $?
  if docker image inspect "$image_tag" >/dev/null 2>&1; then
    return 0
  fi
  local -a build_args=(
    build
    --platform "linux/${docker_arch}"
    -f "$dockerfile"
    -t "$image_tag"
  )
  append_docker_network_args build_args
  append_docker_proxy_args --build-arg build_args
  printf 'event=linux_desktop_build_image_start image=%s arch=%s host_network=%d\n' "$image_tag" "$docker_arch" "$use_host_network"
  docker "${build_args[@]}" "$(dirname -- "$dockerfile")"
}
