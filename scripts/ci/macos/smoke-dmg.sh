#!/usr/bin/env bash
set -euo pipefail

assets=${1:?missing image directory}
arch=${2:?missing architecture}
version=${3:?missing version or dev}
mode=${4:?missing signing mode}
case "$arch" in
  arm64) cpu=arm64 ;;
  amd64) cpu=x86_64 ;;
  *) echo "Unexpected macOS architecture: $arch" >&2; exit 1 ;;
esac
if [[ "$version" == dev ]]; then
  image="windshare-desktop-dev-darwin-$arch-debug.dmg"
  app='WindShare Dev.app'
  bundle_id=top.ourworld.WindShare.Development
else
  image="windshare-desktop-$version-darwin-$arch.dmg"
  app=WindShare.app
  bundle_id=top.ourworld.WindShare
fi
echo "Checking $image ($mode)"
cd "$assets"
manifest="SHA256SUMS-desktop-macos-$arch"
test "$(shasum -a 256 "$image")" = "$(cat "$manifest")"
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
case "$mode" in
  notarized)
    xcrun stapler validate "$image"
    spctl --assess --type open --context context:primary-signature --verbose=4 "$image"
    spctl --assess --type execute --verbose=4 "$installed"
    ;;
  ad-hoc) codesign -dv "$installed" 2>&1 | grep -F 'Signature=adhoc' ;;
  *) echo "Unexpected macOS signing mode: $mode" >&2; exit 1 ;;
esac
"$contents/MacOS/windshare" --host-check
