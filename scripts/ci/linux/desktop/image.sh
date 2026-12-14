#!/usr/bin/env bash
# Shared Docker image resolution and safe proxy passthrough helpers for Linux
# desktop container builds and installation smoke checks.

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
  else
    host="${host%%:*}"
  fi
  host="${host,,}"
  case "$host" in
    localhost|127.*|::1|0:0:0:0:0:0:0:1|0.0.0.0) return 0 ;;
    *) return 1 ;;
  esac
}

# Forward proxy variables to bridge-networked containers only when they do not
# target host loopback, which would otherwise fail inside the container with
# connection refused.
append_docker_proxy_args() {
  local flag="$1"
  local -n _proxy_out="$2"
  local var_name val
  for var_name in HTTP_PROXY HTTPS_PROXY http_proxy https_proxy; do
    if [[ -v "$var_name" && -n "${!var_name}" ]]; then
      val="${!var_name}"
      if is_loopback_proxy_url "$val"; then
        printf 'event=linux_desktop_container_proxy_skipped var=%s reason=loopback_unreachable_in_bridge\n' "$var_name" >&2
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
  if docker image inspect "$image_tag" >/dev/null 2>&1; then
    return 0
  fi
  local -a build_args=(
    build
    --platform "linux/${docker_arch}"
    -f "$dockerfile"
    -t "$image_tag"
  )
  append_docker_proxy_args --build-arg build_args
  printf 'event=linux_desktop_build_image_start image=%s arch=%s\n' "$image_tag" "$docker_arch"
  docker "${build_args[@]}" "$(dirname -- "$dockerfile")"
}
