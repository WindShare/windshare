#!/usr/bin/env bash
set -euo pipefail

script_dir="$(cd -- "$(dirname -- "$0")" && pwd -P)"
smoke_script="$script_dir/smoke-installer.sh"

fail() {
  echo "linux desktop smoke contract: $*" >&2
  exit 1
}

assert_contains() {
  local label="$1" haystack="$2" needle="$3"
  if ! grep -Fq -- "$needle" <<< "$haystack"; then
    fail "$label: expected output to contain '$needle', got: $haystack"
  fi
}

tmp_dir="$(mktemp -d)"
cleanup() {
  rm -rf -- "$tmp_dir"
}
trap cleanup EXIT

stub_bin="$tmp_dir/bin"
assets_dir="$tmp_dir/assets"
mkdir -p "$stub_bin" "$assets_dir"

deb_name="windshare-desktop-dev-linux-amd64-debug.deb"
archive_name="windshare-desktop-dev-linux-amd64-debug.tar.gz"
checksum_name="SHA256SUMS-desktop-linux-amd64"

real_tar="$(command -v tar || true)"

write_checksums() {
  (
    cd -- "$assets_dir"
    for f in "$deb_name" "$archive_name"; do
      printf '%s  %s\n' "$(sha256sum "$f" | awk '{ print $1 }')" "$f"
    done > "$checksum_name"
  )
}

printf 'stub deb\n' > "$assets_dir/$deb_name"
printf 'stub archive\n' > "$assets_dir/$archive_name"
write_checksums

cat > "$stub_bin/dpkg-deb" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
case "${1:-}" in
  -f)
    case "${3:-}" in
      Package) printf '%s\n' "${STUB_DEB_PACKAGE:-windshare-desktop-dev}" ;;
      Architecture) printf '%s\n' "${STUB_DEB_ARCH:-amd64}" ;;
      Version) printf '%s\n' "${STUB_DEB_VERSION:-0.1.0}" ;;
      Installed-Size) printf '%s\n' "${STUB_DEB_SIZE:-4096}" ;;
      Depends) printf '%s\n' "${STUB_DEB_DEPENDS:-}" ;;
      *) exit 1 ;;
    esac
    ;;
  -x)
    dest="$3/usr/lib/${STUB_INSTALL_SUBDIR:-windshare-dev}"
    mkdir -p "$dest"
    printf 'elf\n' > "$dest/windshare"
    printf 'elf\n' > "$dest/libwindshare_host.so"
    printf 'elf\n' > "$dest/libwindshare_shell.so"
    ;;
  *)
    exit 1
    ;;
esac
EOF

cat > "$stub_bin/readelf" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
case "${1:-}" in
  --version-info)
    printf '  0x0010: Name: GLIBC_2.34\n'
    ;;
  -d)
    printf ' 0x0000000000000001 (NEEDED) Shared library: [libc.so.6]\n'
    ;;
  *)
    exit 1
    ;;
esac
EOF

cat > "$stub_bin/nm" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
cat <<'SYMS'
0000000000001000 T nautilus_module_initialize
0000000000001010 T nautilus_module_list_types
0000000000001020 T nautilus_module_shutdown
SYMS
EOF

cat > "$stub_bin/tar" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
if [[ -n "${STUB_USE_REAL_TAR:-}" ]]; then
  exec "$STUB_USE_REAL_TAR" "$@"
fi
case "$*" in
  *"-tzf"*)
    if [[ -v STUB_TAR_ENTRIES ]]; then
      printf '%s' "$STUB_TAR_ENTRIES"
    else
      printf 'windshare-desktop/\nwindshare-desktop/windshare\n'
    fi
    ;;
  *"-tvzf"*)
    if [[ -v STUB_TAR_VERBOSE ]]; then
      printf '%s' "$STUB_TAR_VERBOSE"
    else
      printf 'drwxr-xr-x 0/0 0 2026-01-01 00:00 windshare-desktop/\n'
      printf -- '-rwxr-xr-x 0/0 4 2026-01-01 00:00 windshare-desktop/windshare\n'
    fi
    ;;
  *)
    exit 1
    ;;
esac
EOF

cat > "$stub_bin/docker" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
exit 0
EOF

chmod +x "$stub_bin/dpkg-deb" "$stub_bin/readelf" "$stub_bin/nm" "$stub_bin/tar" "$stub_bin/docker"

run_smoke() {
  local depends="$1"
  PATH="$stub_bin:$PATH" \
    STUB_DEB_DEPENDS="$depends" \
    bash "$smoke_script" \
    --assets-dir "$assets_dir" \
    --arch amd64 \
    --channel development \
    --profile debug \
    --max-glibc 2.35 \
    --deb-images ubuntu:22.04 2>&1
}

# 1. Unversioned FALLBACK_DEB_DEPENDS must fail instead of vacuously passing the libc6 loop.
if output="$(run_smoke "libc6, libgcc-s1, libvulkan1, libxkbcommon0, libxkbcommon-x11-0, libxcb1")"; then
  fail "expected unversioned fallback Depends to fail, but smoke succeeded: $output"
fi
assert_contains "unversioned fallback rejection" "$output" "DEBIAN/control missing versioned libc6 (>= ...) bound"

# 2. Substring package names ending in libc6 must not satisfy the versioned libc6 check.
if output="$(run_smoke "libfoo-libc6 (>= 2.34), libc6, libvulkan1")"; then
  fail "expected substring package libfoo-libc6 to fail, but smoke succeeded: $output"
fi
assert_contains "substring libc6 rejection" "$output" "DEBIAN/control missing versioned libc6 (>= ...) bound"

# 3. Versioned libc6 lower bound exceeding --max-glibc must still fail.
if output="$(run_smoke "libc6 (>= 2.36), libxcb1, libvulkan1")"; then
  fail "expected libc6 (>= 2.36) to exceed max-glibc 2.35, but smoke succeeded: $output"
fi
assert_contains "exceeding max-glibc rejection" "$output" "exceeds max-glibc (2.35)"

# 4. Real dpkg-shlibdeps output (without fontconfig/freetype) passes the audit.
output="$(run_smoke "libc6 (>= 2.34), libgcc-s1 (>= 3.0), libxcb1, libxkbcommon-x11-0 (>= 0.5.0), libxkbcommon0 (>= 0.5.0), libvulkan1")"
assert_contains "valid shlibdeps acceptance" "$output" "event=linux_desktop_smoke_audit_passed"

# 5. Arch-qualified and Debian-revisioned libc6 lower bounds at the ceiling pass.
output="$(run_smoke "libxcb1, libc6:amd64 (>= 2.35-0ubuntu3.8), libvulkan1")"
assert_contains "arch-qualified Debian revision acceptance" "$output" "event=linux_desktop_smoke_audit_passed"

valid_depends="libc6 (>= 2.34), libxcb1, libvulkan1"
run_smoke_tar() {
  local entries="$1" verbose="$2"
  STUB_TAR_ENTRIES="$entries" STUB_TAR_VERBOSE="$verbose" run_smoke "$valid_depends"
}

# 6. Tarball containing a root `.` entry must fail.
if output="$(run_smoke_tar $'./\nwindshare-desktop/\nwindshare-desktop/windshare\n' $'drwxr-xr-x 0/0 0 2026-01-01 00:00 ./\ndrwxr-xr-x 0/0 0 2026-01-01 00:00 windshare-desktop/\n-rwxr-xr-x 0/0 4 2026-01-01 00:00 windshare-desktop/windshare\n')"; then
  fail "expected root dot entry tarball to fail, but smoke succeeded: $output"
fi
assert_contains "root dot entry rejection" "$output" "contains a root dot directory entry"

# 7. Flat tarbomb entries outside windshare-desktop/ must fail.
if output="$(run_smoke_tar $'windshare\ninstall.sh\n' $'-rwxr-xr-x 0/0 4 2026-01-01 00:00 windshare\n-rwxr-xr-x 0/0 4 2026-01-01 00:00 install.sh\n')"; then
  fail "expected flat tarball to fail, but smoke succeeded: $output"
fi
assert_contains "flat tarball rejection" "$output" "contains entry outside windshare-desktop/: windshare"

# 8. Mixed valid root plus stray sibling entry must fail.
if output="$(run_smoke_tar $'windshare-desktop/\nwindshare-desktop/windshare\nstray.txt\n' $'drwxr-xr-x 0/0 0 2026-01-01 00:00 windshare-desktop/\n-rwxr-xr-x 0/0 4 2026-01-01 00:00 windshare-desktop/windshare\n-rw-r--r-- 0/0 4 2026-01-01 00:00 stray.txt\n')"; then
  fail "expected mixed tarball with stray top-level file to fail, but smoke succeeded: $output"
fi
assert_contains "stray sibling rejection" "$output" "contains entry outside windshare-desktop/: stray.txt"

# 9. Path traversal inside windshare-desktop/ must fail.
if output="$(run_smoke_tar $'windshare-desktop/\nwindshare-desktop/../escape\n' $'drwxr-xr-x 0/0 0 2026-01-01 00:00 windshare-desktop/\n-rw-r--r-- 0/0 4 2026-01-01 00:00 windshare-desktop/../escape\n')"; then
  fail "expected path traversal tarball to fail, but smoke succeeded: $output"
fi
assert_contains "path traversal rejection" "$output" "contains entry outside windshare-desktop/: windshare-desktop/../escape"

# 10. Missing explicit windshare-desktop/ directory header must fail.
if output="$(run_smoke_tar $'windshare-desktop/windshare\n' $'-rwxr-xr-x 0/0 4 2026-01-01 00:00 windshare-desktop/windshare\n')"; then
  fail "expected tarball missing top-level directory entry to fail, but smoke succeeded: $output"
fi
assert_contains "missing root directory rejection" "$output" "must contain exactly one windshare-desktop/ directory entry (found 0)"

# 11. Empty windshare-desktop/ directory with no payload files must fail.
if output="$(run_smoke_tar $'windshare-desktop/\n' $'drwxr-xr-x 0/0 0 2026-01-01 00:00 windshare-desktop/\n')"; then
  fail "expected empty windshare-desktop/ tarball to fail, but smoke succeeded: $output"
fi
assert_contains "empty root directory rejection" "$output" "contains no files inside windshare-desktop/"

# 12. Non-0755 mode on windshare-desktop/ must fail.
if output="$(run_smoke_tar $'windshare-desktop/\nwindshare-desktop/windshare\n' $'drwx------ 0/0 0 2026-01-01 00:00 windshare-desktop/\n-rwxr-xr-x 0/0 4 2026-01-01 00:00 windshare-desktop/windshare\n')"; then
  fail "expected 0700 windshare-desktop/ directory to fail, but smoke succeeded: $output"
fi
assert_contains "non-0755 root directory rejection" "$output" "top-level windshare-desktop/ must be a 0755 directory (drwxr-xr-x), got: drwx------"

# 13. Non-root ownership entry must fail.
if output="$(run_smoke_tar $'windshare-desktop/\nwindshare-desktop/windshare\n' $'drwxr-xr-x 1000/1000 0 2026-01-01 00:00 windshare-desktop/\n-rwxr-xr-x 0/0 4 2026-01-01 00:00 windshare-desktop/windshare\n')"; then
  fail "expected non-root ownership tarball to fail, but smoke succeeded: $output"
fi
assert_contains "non-root ownership rejection" "$output" "contains non-root ownership entry"

# 14. End-to-end GNU tar archive creation and layout audit round-trip.
if [[ -n "$real_tar" ]] && "$real_tar" --version 2>/dev/null | grep -Fq 'GNU tar'; then
  real_stage_parent="$tmp_dir/real-stage"
  mkdir -p "$real_stage_parent/windshare-desktop"
  chmod 0755 "$real_stage_parent/windshare-desktop"
  printf 'bin\n' > "$real_stage_parent/windshare-desktop/windshare"
  printf 'doc\n' > "$real_stage_parent/windshare-desktop/README.txt"
  chmod 0755 "$real_stage_parent/windshare-desktop/windshare"
  chmod 0644 "$real_stage_parent/windshare-desktop/README.txt"

  "$real_tar" --owner=0 --group=0 --numeric-owner \
    -czf "$assets_dir/$archive_name" -C "$real_stage_parent" -- windshare-desktop
  write_checksums
  output="$(STUB_USE_REAL_TAR="$real_tar" run_smoke "$valid_depends")"
  assert_contains "real GNU tar single-root acceptance" "$output" "event=linux_desktop_smoke_audit_passed"

  "$real_tar" --owner=0 --group=0 --numeric-owner \
    -czf "$assets_dir/$archive_name" -C "$real_stage_parent/windshare-desktop" -- README.txt windshare
  write_checksums
  if output="$(STUB_USE_REAL_TAR="$real_tar" run_smoke "$valid_depends")"; then
    fail "expected real GNU tar flat archive to fail, but smoke succeeded: $output"
  fi
  assert_contains "real GNU tar flat rejection" "$output" "contains entry outside windshare-desktop/"

  if [[ "$(uname -s)" == "Linux" ]]; then
    chmod 0700 "$real_stage_parent/windshare-desktop"
    "$real_tar" --owner=0 --group=0 --numeric-owner \
      -czf "$assets_dir/$archive_name" -C "$real_stage_parent" -- windshare-desktop
    write_checksums
    if output="$(STUB_USE_REAL_TAR="$real_tar" run_smoke "$valid_depends")"; then
      fail "expected real GNU tar 0700 root archive to fail, but smoke succeeded: $output"
    fi
    assert_contains "real GNU tar 0700 root rejection" "$output" "top-level windshare-desktop/ must be a 0755 directory (drwxr-xr-x), got: drwx------"
  fi
fi

# 15. CLI argument validation and missing checksum manifest hint.
status=0
err="$(bash "$smoke_script" --assets-dir 2>&1 >/dev/null)" || status=$?
if [[ "$status" -ne 2 ]]; then
  fail "expected missing --assets-dir value to exit 2, got $status: $err"
fi
assert_contains "missing option value prints usage" "$err" "usage: scripts/ci/linux/desktop/smoke-installer.sh"

rm -f -- "$assets_dir/$checksum_name"
if output="$(run_smoke "$valid_depends")"; then
  fail "expected missing checksum manifest to fail, but smoke succeeded: $output"
fi
assert_contains "missing checksum manifest gives actionable hint" "$output" "WINDSHARE_DESKTOP_CHECKSUM_MANIFEST=$checksum_name"

echo "linux desktop smoke tests: PASS"
