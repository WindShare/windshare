#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/../../.."
probe=scripts/deploy/network/verify-mainland.sh
host=mirror.example
version=v1.2.3
desktop=windshare-desktop-$version-windows-x64.exe
cli=windshare-$version-linux-amd64.tar.gz

# Exercise the actual probe against an isolated node, including requests that
# would otherwise succeed via the global fallback instead of this mirror.
curl() {
  local headers out target range
  while (( $# > 1 )); do
    case $1 in
      --connect-to) target=$2; shift ;;
      --range) range=$2; shift ;;
      -D) headers=$2; shift ;;
      -o) out=$2; shift ;;
    esac
    shift
  done
  [[ $target == "ws.ourworld.top:443:$host:443" ]] || return 1
  local type=text/plain
  case $1 in
    https://ws.ourworld.top/get-wind.sh)
      echo 'DEFAULT_DOWNLOAD_BASE="https://ws.ourworld.top/downloads"' > "$out" ;;
    https://ws.ourworld.top/.well-known/windshare-network)
      type=application/json; echo '{}' > "$out" ;;
    https://ws.ourworld.top/downloads/latest)
      echo "$version" > "$out" ;;
    https://ws.ourworld.top/downloads/manifest.json)
      type=application/json
      printf '{"version":"%s","files":["%s"%s]}\n' "$version" "$desktop" "$cli_entry" > "$out" ;;
    "https://ws.ourworld.top/downloads/$version/SHA256SUMS")
      printf '%064d  %s\n' 0 "$desktop" 1 "$cli" > "$out" ;;
    "https://ws.ourworld.top/downloads/$version/$cli")
      [[ $range == 0-0 ]] || return 1
      printf x > "$out"
      echo "$archive_status"
      return ;;
    *) echo "Unexpected URL $1" >&2; return 1 ;;
  esac
  echo "Content-Type: $type" > "$headers"
  echo 200
}
export -f curl
export host version desktop cli cli_entry archive_status
archive_status=206
cli_entry=",\"$cli\""
[[ $(bash "$probe" frontend "$host") == "$version" ]]
cli=windshare-cli-$version-linux-x64.tar.gz
cli_entry=",\"$cli\""
[[ $(bash "$probe" downloads "$host" "$version") == "$version" ]]

expect_failure() {
  local log
  if log=$(bash "$probe" downloads "$host" "$1" 2>&1) || [[ $log != *"$2"* ]]; then
    echo "Expected '$2', got '$log'" >&2
    exit 1
  fi
}
expect_failure v1.2.4 mirror_version_mismatch
cli_entry='' expect_failure "$version" 'client assets differ'
archive_status=404 expect_failure "$version" 'HTTP 404'
archive_status=200 expect_failure "$version" 'HTTP 200'
