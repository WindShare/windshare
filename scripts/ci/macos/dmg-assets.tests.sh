#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/../../.."
source scripts/ci/macos/dmg-assets.sh

fixture=testdata/release/macos-dmg.json
version="$(jq -er .version "$fixture" | tr -d '\r')"
work="$(mktemp -d)"
trap 'rm -rf -- "$work"' EXIT

fail() {
  echo "macOS DMG assets: $1" >&2
  exit 1
}

[[ "$(expected_macos_dmg dev arm64 unnotarized)" == windshare-desktop-dev-darwin-arm64-debug-unnotarized.dmg ]] ||
  fail 'unexpected development image name'

for distribution in notarized unnotarized; do
  publish="$work/$distribution"
  mkdir "$publish"
  expected=()
  for arch in x64 arm64; do
    dir="$work/release-desktop-macos-$arch"
    mkdir -p "$dir"
    image="$(jq -er --arg arch "$arch" --arg mode "$distribution" \
      '.images[] | select(.arch == $arch and .distribution == $mode) | .filename' "$fixture" | tr -d '\r')"
    expected+=("$image")
    printf '%s\0%s\r\n' "$arch" "$distribution" > "$dir/$image"
    digest="$(sha256sum "$dir/$image" | cut -d ' ' -f 1)"
    printf '%s  %s\n' "$digest" "$image" > "$dir/SHA256SUMS-desktop-macos-$arch"
  done

  names="$(stage_macos_dmgs "$work" "$publish" "$version" "$distribution")"
  [[ "$(LC_ALL=C sort <<< "$names")" == "$(printf '%s\n' "${expected[@]}" | LC_ALL=C sort)" ]] || fail "unexpected release set: $names"
  for arch in x64 arm64; do
    dir="$work/release-desktop-macos-$arch"
    (cd "$publish" && sha256sum -c "$dir/SHA256SUMS-desktop-macos-$arch")
  done
done

publish="$work/rejected"
mkdir "$publish"
expect_rejection() {
  local reason=$1
  if stage_macos_dmgs "$work" "$publish" "$2" "$3" >/dev/null 2>&1; then
    fail "accepted $reason"
  fi
  if compgen -G "$publish/*.dmg" >/dev/null; then
    fail "staged a partial release for $reason"
  fi
}

# Both variants remain on disk. Only the unnotarized images are in the manifests.
expect_rejection 'wrong distribution' "$version" notarized
expect_rejection 'wrong version' "${version}0" unnotarized
arm="$work/release-desktop-macos-arm64"
intel="$work/release-desktop-macos-x64"
manifest="$arm/SHA256SUMS-desktop-macos-arm64"
entry="$(cat "$manifest")"
cp "$intel/${expected[0]}" "$arm/"
cp "$intel/SHA256SUMS-desktop-macos-x64" "$manifest"
expect_rejection 'wrong architecture with valid checksum' "$version" unnotarized
printf '%s\n%s\n' "$entry" "$entry" > "$manifest"
expect_rejection 'duplicate entry' "$version" unnotarized
printf '%s\n' "$entry" > "$manifest"
printf 'changed' >> "$arm/${expected[1]}"
expect_rejection 'changed DMG' "$version" unnotarized
