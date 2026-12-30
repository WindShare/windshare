#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/../../.."

# A frontend deploy may legitimately observe a lagging mirror. An explicit
# mirror switch must prove the requested release is now the one users get.
readonly version_re='^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$'
if [[ ${1:-} == frontend && $# == 2 ]]; then
  expected_version=''
elif [[ ${1:-} == downloads && $# == 3 && $3 =~ $version_re ]]; then
  expected_version=$3
else
  echo 'usage: verify-mainland.sh frontend <node-host> | downloads <node-host> <vX.Y.Z>' >&2
  exit 2
fi
node_host=$2
[[ $node_host =~ ^[a-zA-Z0-9.-]+$ ]] || { echo 'Invalid node host' >&2; exit 2; }

probe_dir=$(mktemp -d)
trap 'rm -rf -- "$probe_dir"' EXIT
# Preserve TLS and Host while bypassing split DNS and the global Worker.
fetch() {
  curl -q -sS --noproxy '*' --connect-timeout 15 --max-time 30 --retry 2 --retry-delay 2 \
    --connect-to "ws.ourworld.top:443:${node_host}:443" -w '%{http_code}' "$@"
}

probe() {
  local path="$1" expected_ct="$2" out_body="$3"
  local headers="$probe_dir/headers" status
  status=$(fetch -D "$headers" -o "$out_body" "https://ws.ourworld.top${path}")
  if [[ $status != 200 ]]; then
    echo "mainland ingress drift on ${path}: expected HTTP 200, got ${status}" >&2
    exit 1
  fi
  if [[ -n "$expected_ct" ]] && ! grep -qiE "^content-type:[[:space:]]*${expected_ct}" "$headers"; then
    echo "mainland ingress drift on ${path}: unexpected Content-Type" >&2
    exit 1
  fi
}

if [[ $1 == frontend ]]; then
  probe "/get-wind.sh" "text/plain" "$probe_dir/get-wind.sh"
  grep -Fq 'DEFAULT_DOWNLOAD_BASE="https://ws.ourworld.top/downloads"' "$probe_dir/get-wind.sh" || {
    echo "mainland ingress drift on /get-wind.sh: missing stamped download base" >&2
    exit 1
  }
  probe "/.well-known/windshare-network" "application/json" "$probe_dir/network.json"
fi

probe "/downloads/latest" "text/plain" "$probe_dir/latest"
mirrored_version=$(<"$probe_dir/latest")
mirrored_version=${mirrored_version%$'\r'}
if [[ ! $mirrored_version =~ $version_re ]]; then
  echo 'Invalid mirror version in /downloads/latest' >&2
  exit 1
fi
if [[ -n $expected_version && $mirrored_version != "$expected_version" ]]; then
  printf 'event=mirror_version_mismatch expected=%s actual=%s\n' "$expected_version" "$mirrored_version" >&2
  exit 1
fi
probe "/downloads/manifest.json" "application/json" "$probe_dir/manifest.json"
probe "/downloads/${mirrored_version}/SHA256SUMS" "" "$probe_dir/SHA256SUMS"

# A subset check would accept a stale installer dropping every CLI package.
archive=$(node --input-type=module - "$mirrored_version" "$probe_dir" <<'JS'
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { buildDownloadsManifest } from './scripts/deploy/cloudflare/release/downloads.mjs';
const [version, dir] = process.argv.slice(2);
const actual = JSON.parse(readFileSync(dir + '/manifest.json', 'utf8'));
const expected = buildDownloadsManifest(version, readFileSync(dir + '/SHA256SUMS', 'utf8'));
assert.equal(actual.version, version, 'mainland manifest version differs from latest');
assert.deepEqual(actual.files.sort(), expected.files, 'mainland client assets differ from SHA256SUMS');
const cli = expected.files.find(name => !name.startsWith('windshare-desktop-'));
assert.ok(cli, 'No CLI archive in mirror checksums');
console.log(cli);
JS
)

# A real byte-range GET catches missing files and SPA fallbacks without
# downloading a multi-megabyte archive on every deployment.
path="/downloads/$mirrored_version/$archive"
if ! status=$(fetch --range 0-0 --max-filesize 1 -o "$probe_dir/sample" "https://ws.ourworld.top$path") ||
    [[ $status != 206 || ! -s $probe_dir/sample ]]; then
  printf 'event=mirror_archive_failed version=%s archive=%s expected=206 actual="HTTP %s"\n' \
    "$mirrored_version" "$archive" "$status" >&2
  exit 1
fi
printf 'event=mirror_verified version=%s archive=%s\n' "$mirrored_version" "$archive" >&2
printf '%s\n' "$mirrored_version"
