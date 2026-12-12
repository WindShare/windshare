#!/usr/bin/env bash
# Run only against the freshly extracted development archive in the macOS job.
set -euo pipefail

work_dir="${1:?expected the archive verification directory}"
probe="$work_dir/LaunchProbe.app"
macos="$probe/Contents/MacOS"
plist="$probe/Contents/Info.plist"
lsregister=/System/Library/Frameworks/CoreServices.framework/Frameworks/LaunchServices.framework/Support/lsregister

# Cargo builds the feature-enabled CLI for this integration test. The signed
# archive under test keeps its normal build and never starts profiling.
rustup run stable cargo test --locked --manifest-path desktop/Cargo.toml \
  -p windshare-desktop --features motion-profile --test motion_profile_tests
mkdir -p "$macos"
cp desktop/target/debug/windshare "$macos/windshare"
rustup run stable rustc --edition 2024 scripts/ci/macos/launch-probe.rs -o "$macos/probe"
plutil -create xml1 "$plist"
plutil -insert CFBundlePackageType -string APPL "$plist"
plutil -insert CFBundleIdentifier -string "top.ourworld.WindShare.LaunchProbe.$(uuidgen)" "$plist"
plutil -insert CFBundleExecutable -string probe "$plist"
plutil -insert CFBundleVersion -string 1 "$plist"
plutil -insert LSBackgroundOnly -bool YES "$plist"
codesign --force --sign - "$macos/windshare"
codesign --force --sign - "$probe"
trap '"$lsregister" -u "$probe" >/dev/null 2>&1 || true' EXIT

WINDSHARE_LAUNCH_FIXTURES="$work_dir" rustup run stable cargo test \
  --manifest-path desktop/Cargo.toml --locked -p windshare-activation --lib --features window \
  -- macos::launcher_tests::packaged_cli_handoff --exact --ignored --nocapture
# A stale cargo filter can exit successfully with zero matching tests.
test -f "$work_dir/launch-report"
