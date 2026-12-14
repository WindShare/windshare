#!/usr/bin/env bash
set -euo pipefail

assets=${1:?missing image directory}
arch=${2:?missing architecture}
version=${3:?missing version or dev}
distribution=${4:?missing macOS distribution}
case "$distribution" in
  notarized) suffix='' ;;
  unnotarized) suffix='-unnotarized' ;;
  *) echo "Unexpected macOS distribution: $distribution" >&2; exit 1 ;;
esac
case "$arch" in
  arm64) cpu=arm64 ;;
  amd64) cpu=x86_64 ;;
  *) echo "Unexpected macOS architecture: $arch" >&2; exit 1 ;;
esac
if [[ "$version" == dev ]]; then
  image="windshare-desktop-dev-darwin-$arch-debug${suffix}.dmg"
  app='WindShare Dev.app'
  bundle_id=top.ourworld.WindShare.Development
else
  image="windshare-desktop-$version-darwin-$arch${suffix}.dmg"
  app=WindShare.app
  bundle_id=top.ourworld.WindShare
fi
echo "Checking $image ($distribution)"
cd "$assets"
checksum="$(shasum -a 256 "$image")"
if [[ -n "${WINDSHARE_DESKTOP_CHECKSUM_MANIFEST:-}" ]]; then
  expected="$(awk -v name="$image" '$2 == name && NF == 2 {print; count++} END {if (count != 1) exit 1}' "$WINDSHARE_DESKTOP_CHECKSUM_MANIFEST")"
  test "$checksum" = "$expected"
else
  test "${checksum%% *}" = "$(cat "$image.sha256")"
fi
work="$(mktemp -d "${RUNNER_TEMP:-/tmp}/windshare-mount.XXXXXXXX")"
volume="$work/volume"
mounted=false
cleanup() {
  if "$mounted"; then
    hdiutil detach "$volume" || return 1
  fi
  rm -rf -- "$work"
}
trap cleanup EXIT

hdiutil attach -readonly -nobrowse -mountpoint "$volume" "$image"
mounted=true
test "$(readlink "$volume/Applications")" = /Applications
test ! -e "$volume/install.sh"
test -d "$volume/$app"
test ! -L "$volume/$app"
# Detach before running so no dependency can resolve against the build volume.
installed="$work/Applications/$app"
mkdir "$work/Applications"
ditto "$volume/$app" "$installed"
hdiutil detach "$volume"
mounted=false
contents="$installed/Contents"
plist="$contents/Info.plist"
test "$(plutil -extract CFBundleIdentifier raw -o - "$plist")" = "$bundle_id"
if [[ "$version" != dev ]]; then
  test "$(plutil -extract CFBundleShortVersionString raw -o - "$plist")" = "${version#v}"
  test "$(plutil -extract CFBundleVersion raw -o - "$plist")" = "${version#v}"
fi
test -s "$contents/Resources/WindShare.icns"
test -s "$contents/Resources/Licenses/LICENSE"
test "$(lipo -archs "$contents/MacOS/windshare")" = "$cpu"
test "$(lipo -archs "$contents/Frameworks/libwindshare_host.dylib")" = "$cpu"
codesign --verify --deep --strict --verbose=4 "$installed"
# The release request determines the checks, independently of the packaging process.
codesign -dv --verbose=4 "$installed"
if [[ "$distribution" == notarized ]]; then
  codesign --verify --strict "$image"
  xcrun stapler validate "$image"
  spctl --assess --type open --context context:primary-signature --verbose=4 "$image"
  spctl --assess --type execute --verbose=4 "$installed"
fi
"$contents/MacOS/windshare" --host-check
