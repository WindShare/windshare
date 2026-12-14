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

printf 'stub deb\n' > "$assets_dir/$deb_name"
printf 'stub archive\n' > "$assets_dir/$archive_name"
(
  cd -- "$assets_dir"
  for f in "$deb_name" "$archive_name"; do
    printf '%s  %s\n' "$(sha256sum "$f" | awk '{ print $1 }')" "$f"
  done > "$checksum_name"
)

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
case "$*" in
  *"-tzf"*)
    printf 'windshare-desktop/\nwindshare-desktop/windshare\n'
    ;;
  *"-tvzf"*)
    printf 'drwxr-xr-x 0/0 0 2026-01-01 00:00 windshare-desktop/\n'
    printf -- '-rwxr-xr-x 0/0 4 2026-01-01 00:00 windshare-desktop/windshare\n'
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

echo "linux desktop smoke tests: PASS"
