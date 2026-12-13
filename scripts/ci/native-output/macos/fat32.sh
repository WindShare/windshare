#!/usr/bin/env bash
set -euo pipefail

workspace="$(mktemp -d "${RUNNER_TEMP:-${TMPDIR:-/tmp}}/windshare-fat32.XXXXXX")"
image="$workspace/volume.sparseimage"
mount_dir="$workspace/mount"
binary="$workspace/output.test"
mounted=false

cleanup() {
  if "$mounted"; then hdiutil detach "$mount_dir" || return 1; fi
  rm -f "$image" "$binary"
  if [[ -d "$mount_dir" ]]; then rmdir "$mount_dir"; fi
  rmdir "$workspace"
}
trap cleanup EXIT

# Keep the toolchain and executable on the host. Only test data belongs on FAT32.
go test -c -o "$binary" ./osfs/internal/output
test_pattern='^TestUnixPublicationIdentity$'
# A stale -test.run selector would otherwise report success without testing the image.
"$binary" -test.list "$test_pattern" | grep -E "$test_pattern"
hdiutil create -type SPARSE -size 1g -layout NONE -fs FAT32 -volname WINDTEST "$image"
mkdir "$mount_dir"
hdiutil attach -nobrowse -mountpoint "$mount_dir" "$image"
mounted=true
diskutil info "$mount_dir"
[[ "$(stat -f %d "$mount_dir")" != "$(stat -f %d "$workspace")" ]]
TMPDIR="$mount_dir" "$binary" -test.run "$test_pattern" -test.v -test.count=1 -test.timeout=60s
