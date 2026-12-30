#!/usr/bin/env bash
# End-to-end verification for packaged Linux desktop .deb and .tar.gz artifacts:
# verifies SHA-256 manifests, Debian metadata, ELF GLIBC ceiling, Nautilus ABI,
# tarball ownership/layout, real apt install/upgrade/remove across target distros,
# and archive user/system lifecycles.
set -euo pipefail

script_dir="$(cd -- "$(dirname -- "$0")" && pwd -P)"
dockerfile="$script_dir/build.Dockerfile"
# shellcheck source=image.sh
source "$script_dir/image.sh"

usage() {
  cat >&2 <<'EOF'
usage: scripts/ci/linux/desktop/smoke-installer.sh \
  --assets-dir <dir> \
  --arch <x64|arm64> \
  [--channel <release|development>] \
  [--profile <release|debug>] \
  [--version <vX.Y.Z>] \
  [--max-glibc <X.Y>] \
  [--deb-images <img1,img2,...>] \
  [--archive-image <img>]

env:
  WINDSHARE_LINUX_DESKTOP_DOCKER_HOST_NETWORK=1 use host networking (required for loopback proxies)
EOF
  exit 2
}

assets_dir=""
asset_arch=""
channel="release"
profile="release"
version=""
max_glibc="2.35"
deb_images_csv="ubuntu:22.04,ubuntu:24.04,debian:12"
archive_image="ubuntu:22.04"

while (( $# > 0 )); do
  case "$1" in
    --assets-dir) (( $# >= 2 )) || usage; assets_dir="$2"; shift 2 ;;
    --arch) (( $# >= 2 )) || usage; asset_arch="$2"; shift 2 ;;
    --channel) (( $# >= 2 )) || usage; channel="$2"; shift 2 ;;
    --profile) (( $# >= 2 )) || usage; profile="$2"; shift 2 ;;
    --version) (( $# >= 2 )) || usage; version="$2"; shift 2 ;;
    --max-glibc) (( $# >= 2 )) || usage; max_glibc="$2"; shift 2 ;;
    --deb-images) (( $# >= 2 )) || usage; deb_images_csv="$2"; shift 2 ;;
    --archive-image) (( $# >= 2 )) || usage; archive_image="$2"; shift 2 ;;
    -h|--help) usage ;;
    *) echo "Unknown argument: $1" >&2; usage ;;
  esac
done

[[ -n "$assets_dir" && -d "$assets_dir" ]] || { echo "Missing --assets-dir: $assets_dir" >&2; exit 2; }
# Docker and Debian use the same platform names, independently of the download label.
case "$asset_arch" in
  x64) arch=amd64 ;;
  arm64) arch=arm64 ;;
  *) echo "Unsupported --arch: $asset_arch" >&2; exit 2 ;;
esac
[[ "$channel" == "release" || "$channel" == "development" ]] || { echo "Unsupported --channel: $channel" >&2; exit 2; }
[[ "$profile" == "release" || "$profile" == "debug" ]] || { echo "Unsupported --profile: $profile" >&2; exit 2; }
[[ "$max_glibc" =~ ^[0-9]+\.[0-9]+$ ]] || { echo "Invalid --max-glibc: $max_glibc" >&2; exit 2; }

use_host_network="$(resolve_linux_desktop_docker_host_network)"

IFS=',' read -r -a raw_deb_images <<< "$deb_images_csv"
deb_images=()
for image in "${raw_deb_images[@]}"; do
  [[ -n "$image" ]] || continue
  deb_images+=("$image")
done
if (( ${#deb_images[@]} == 0 )); then
  echo "Missing --deb-images: specify at least one container image" >&2
  exit 2
fi

if [[ -n "$version" ]]; then
  [[ "$channel" == "release" ]] || { echo "--version is only valid when --channel is release" >&2; exit 2; }
  [[ "$profile" == "release" ]] || { echo "--version requires --profile release" >&2; exit 2; }
  [[ "$version" =~ ^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$ ]] || {
    echo "Invalid release version: $version" >&2
    exit 2
  }
  expected_deb_version="${version#v}"
  artifact_base="windshare-desktop-${version}-linux-${asset_arch}"
else
  [[ "$channel" == "development" ]] || { echo "Release smoke verification requires --version" >&2; exit 2; }
  expected_deb_version=""
  artifact_base="windshare-desktop-dev-linux-${asset_arch}-${profile}"
fi

deb_name="${artifact_base}.deb"
archive_name="${artifact_base}.tar.gz"
archive_root_dir="windshare-desktop"
checksum_name="SHA256SUMS-desktop-linux-${asset_arch}"

if [[ "$channel" == "release" ]]; then
  pkg_name="windshare-desktop"
  install_subdir="windshare"
  bin_name="windshare"
  app_id="top.ourworld.WindShare"
  nautilus_lib="libwindshare-nautilus.so"
  service_menu="windshare-servicemenu.desktop"
  nemo_action="windshare.nemo_action"
  script_name="Share with WindShare"
else
  pkg_name="windshare-desktop-dev"
  install_subdir="windshare-dev"
  bin_name="windshare-dev"
  app_id="top.ourworld.WindShare.Development"
  nautilus_lib="libwindshare-nautilus-dev.so"
  service_menu="windshare-dev-servicemenu.desktop"
  nemo_action="windshare-dev.nemo_action"
  script_name="Share with WindShare (Dev)"
fi

if [[ "$arch" == "arm64" ]]; then
  multiarch="aarch64-linux-gnu"
else
  multiarch="x86_64-linux-gnu"
fi

resolved_assets="$(cd -- "$assets_dir" && pwd -P)"
deb_path="$resolved_assets/$deb_name"
archive_path="$resolved_assets/$archive_name"
checksum_path="$resolved_assets/$checksum_name"

test -f "$deb_path" || { echo "Missing Linux desktop .deb: $deb_path" >&2; exit 1; }
test -f "$archive_path" || { echo "Missing Linux desktop archive: $archive_path" >&2; exit 1; }
test -f "$checksum_path" || {
  echo "Missing Linux desktop checksum manifest: $checksum_path (set WINDSHARE_DESKTOP_CHECKSUM_MANIFEST=$checksum_name when packaging)" >&2
  exit 1
}

printf 'event=linux_desktop_smoke_checksums_start manifest=%s\n' "$checksum_name"
(
  cd -- "$resolved_assets"
  mapfile -t actual_files < <(awk 'NF == 2 { print $2 }' "$checksum_name" | LC_ALL=C sort)
  mapfile -t expected_files < <(printf '%s\n' "$deb_name" "$archive_name" | LC_ALL=C sort)
  if [[ "${#actual_files[@]}" -ne 2 || "${actual_files[0]}" != "${expected_files[0]}" || "${actual_files[1]}" != "${expected_files[1]}" ]]; then
    echo "Unexpected entries in $checksum_path: ${actual_files[*]}" >&2
    exit 1
  fi
  sha256sum -c "$checksum_name"
)

# Audit Debian metadata, GLIBC version ceiling, Nautilus extension ABI, and tarball
# structure/ownership using host tools when available, or inside the baseline image otherwise.
# Use single-quoted heredocs so embedded quotes remain literal and immune to escaping drift.
read -r -d '' audit_script <<'EOF' || true
set -euo pipefail
deb_file="$1"
archive_file="$2"
pkg_name="$3"
arch="$4"
expected_version="$5"
max_glibc="$6"
install_subdir="$7"
archive_root_dir="$8"

actual_pkg="$(dpkg-deb -f "$deb_file" Package)"
actual_arch="$(dpkg-deb -f "$deb_file" Architecture)"
actual_ver="$(dpkg-deb -f "$deb_file" Version)"
actual_size="$(dpkg-deb -f "$deb_file" Installed-Size)"
actual_deps="$(dpkg-deb -f "$deb_file" Depends)"

test "$actual_pkg" = "$pkg_name" || { echo "Package=$actual_pkg, want $pkg_name" >&2; exit 1; }
test "$actual_arch" = "$arch" || { echo "Architecture=$actual_arch, want $arch" >&2; exit 1; }
if [[ -n "$expected_version" ]]; then
  test "$actual_ver" = "$expected_version" || { echo "Version=$actual_ver, want $expected_version" >&2; exit 1; }
else
  test -n "$actual_ver" || { echo "Missing Version in DEBIAN/control" >&2; exit 1; }
fi
[[ "$actual_size" =~ ^[1-9][0-9]*$ ]] || { echo "Invalid Installed-Size: $actual_size" >&2; exit 1; }
grep -Eq '(^|, )libvulkan1([ ,]|$)' <<< "$actual_deps" || { echo "Depends missing libvulkan1: $actual_deps" >&2; exit 1; }
if grep -Eq '(^|, |\| )[a-z0-9.+-]*t64([ ,|:]|$)' <<< "$actual_deps"; then
  echo "Depends leaked Ubuntu 24.04 t64 package name (breaks Ubuntu 22.04 / Debian 12): $actual_deps" >&2
  exit 1
fi

version_le() {
  local lhs="$1" rhs="$2"
  [[ "$(printf '%s\n%s\n' "$lhs" "$rhs" | sort -V | tail -n 1)" == "$rhs" ]]
}

# Require at least one versioned libc6 (>= X.Y) lower bound from dpkg-shlibdeps so
# silent fallback to unversioned FALLBACK_DEB_DEPENDS cannot slip past PR CI, and
# enforce max-glibc (including Debian revisions).
libc6_bounds=0
while IFS= read -r bound; do
  [[ -n "$bound" ]] || continue
  libc6_bounds=$((libc6_bounds + 1))
  if ! version_le "$bound" "$max_glibc"; then
    echo "DEBIAN/control libc6 bound ($bound) exceeds max-glibc ($max_glibc): $actual_deps" >&2
    exit 1
  fi
done < <({ grep -oE '(^|[,|][[:space:]]*)libc6(:[a-z0-9-]+)? \(>= [0-9]+\.[0-9]+(\.[0-9]+)?([~+-][^)]+)?\)' <<< "$actual_deps" || true; } | sed -E 's/.*>= ([0-9]+\.[0-9]+(\.[0-9]+)?).*/\1/')
if (( libc6_bounds == 0 )); then
  echo "DEBIAN/control missing versioned libc6 (>= ...) bound (dpkg-shlibdeps may have fallen back): $actual_deps" >&2
  exit 1
fi

unpack_dir="$(mktemp -d)"
trap 'rm -rf -- "$unpack_dir"' EXIT
dpkg-deb -x "$deb_file" "$unpack_dir"

app_dir="$unpack_dir/usr/lib/$install_subdir"
for bin in "$app_dir/windshare" "$app_dir/libwindshare_host.so" "$app_dir/libwindshare_shell.so"; do
  test -f "$bin" || { echo "Missing ELF binary in .deb: $bin" >&2; exit 1; }
  # Capture readelf separately so corrupt/non-ELF files fail immediately instead of
  # being masked by `|| true` when tolerating an empty GLIBC match.
  version_info="$(readelf --version-info "$bin")"
  max_sym="$(grep -oE 'GLIBC_[0-9.]+' <<< "$version_info" | sed 's/^GLIBC_//' | sort -Vu | tail -n 1 || true)"
  if [[ -n "$max_sym" ]] && ! version_le "$max_sym" "$max_glibc"; then
    echo "ELF $bin requires GLIBC_$max_sym which exceeds max-glibc $max_glibc" >&2
    exit 1
  fi
  printf 'event=linux_desktop_smoke_elf_ok binary=%s max_glibc=%s\n' "$(basename -- "$bin")" "${max_sym:-none}"
done

shell_so="$app_dir/libwindshare_shell.so"
defined_syms="$(nm -D --defined-only "$shell_so" | awk '{ print $3 }')"
for sym in nautilus_module_initialize nautilus_module_list_types nautilus_module_shutdown; do
  grep -Fxq "$sym" <<< "$defined_syms" || {
    echo "libwindshare_shell.so missing exported Nautilus symbol: $sym" >&2
    exit 1
  }
done
dynamic_deps="$(readelf -d "$shell_so")"
if grep -Fq 'libnautilus-extension' <<< "$dynamic_deps"; then
  echo "libwindshare_shell.so must not hard-link libnautilus-extension" >&2
  exit 1
fi

# Verify tarball wraps all entries inside one root directory (no `.` entry, no scattered
# top-level files, no `..` traversal), normalizes ownership to numeric root (0/0), and
# sets the top-level directory itself to 0755.
tar_entries="$(LC_ALL=C tar -tzf "$archive_file")"
if [[ -z "$tar_entries" ]]; then
  echo "Archive $archive_file is empty" >&2
  exit 1
fi
if grep -Eq '^\./?$' <<< "$tar_entries"; then
  echo "Archive $archive_file contains a root dot directory entry" >&2
  exit 1
fi
bad_entry="$(LC_ALL=C awk -v root="$archive_root_dir" '
  $0 != root "/" && index($0, root "/") != 1 { print; exit }
  $0 ~ /(^|\/)\.\.(\/|$)/ { print; exit }
' <<< "$tar_entries")"
if [[ -n "$bad_entry" ]]; then
  echo "Archive $archive_file contains entry outside ${archive_root_dir}/: $bad_entry" >&2
  exit 1
fi
root_entry_count="$(LC_ALL=C awk -v root="$archive_root_dir" '$0 == root "/" { c++ } END { print c + 0 }' <<< "$tar_entries")"
if (( root_entry_count != 1 )); then
  echo "Archive $archive_file must contain exactly one ${archive_root_dir}/ directory entry (found $root_entry_count)" >&2
  exit 1
fi
if ! LC_ALL=C awk -v root="$archive_root_dir" 'index($0, root "/") == 1 && length($0) > length(root) + 1 { found = 1; exit } END { exit(found ? 0 : 1) }' <<< "$tar_entries"; then
  echo "Archive $archive_file contains no files inside ${archive_root_dir}/" >&2
  exit 1
fi
tar_verbose="$(LC_ALL=C tar --numeric-owner -tvzf "$archive_file")"
bad_owner="$(LC_ALL=C awk '$2 != "0/0" { print; exit }' <<< "$tar_verbose")"
if [[ -n "$bad_owner" ]]; then
  echo "Archive $archive_file contains non-root ownership entry: $bad_owner" >&2
  exit 1
fi
root_verbose_modes="$(LC_ALL=C awk -v root="$archive_root_dir" '
  {
    line = $0
    for (i = 1; i <= 5; i++) {
      sub(/^[ \t]*[^ \t]+[ \t]+/, "", line)
    }
    if (line == root "/" || line == root) {
      print $1
    }
  }
' <<< "$tar_verbose")"
if [[ "$root_verbose_modes" != "drwxr-xr-x" ]]; then
  echo "Archive $archive_file top-level ${archive_root_dir}/ must be a 0755 directory (drwxr-xr-x), got: ${root_verbose_modes:-missing}" >&2
  exit 1
fi

printf 'event=linux_desktop_smoke_audit_passed package=%s version=%s arch=%s depends=%q\n' \
  "$actual_pkg" "$actual_ver" "$actual_arch" "$actual_deps"
EOF

printf 'event=linux_desktop_smoke_audit_start deb=%s archive=%s max_glibc=%s\n' "$deb_name" "$archive_name" "$max_glibc"
if command -v dpkg-deb >/dev/null 2>&1 && command -v readelf >/dev/null 2>&1 && command -v nm >/dev/null 2>&1; then
  bash -c "$audit_script" _ "$deb_path" "$archive_path" "$pkg_name" "$arch" "$expected_deb_version" "$max_glibc" "$install_subdir" "$archive_root_dir"
else
  audit_image="$(linux_desktop_build_image_tag "$arch" "$dockerfile")"
  ensure_linux_desktop_build_image "$audit_image" "$arch" "$dockerfile"
  docker run --rm --platform "linux/${arch}" -v "$resolved_assets:/assets:ro" "$audit_image" \
    bash -c "$audit_script" _ "/assets/$deb_name" "/assets/$archive_name" "$pkg_name" "$arch" "$expected_deb_version" "$max_glibc" "$install_subdir" "$archive_root_dir"
fi

# Verify real apt-get installation, unprivileged --host-check, file integration layout,
# copyright notices, dpkg reinstall/upgrade, and clean apt-get removal on each target distro.
read -r -d '' deb_install_script <<'EOF' || true
set -euo pipefail
export DEBIAN_FRONTEND=noninteractive
deb_file="$1"
pkg_name="$2"
install_subdir="$3"
bin_name="$4"
app_id="$5"
multiarch="$6"
nautilus_lib="$7"
service_menu="$8"
nemo_action="$9"

apt-get -o Acquire::Retries=5 update -qq
apt-get -o Acquire::Retries=5 install -y -qq --no-install-recommends "$deb_file"

useradd -m -s /bin/bash smokeuser
su -l -s /bin/bash smokeuser -c "/usr/bin/$bin_name --host-check"

app_dir="/usr/lib/$install_subdir"
for f in windshare libwindshare_host.so libwindshare_shell.so README.txt; do
  test -f "$app_dir/$f"
done
test "$(readlink -f "/usr/bin/$bin_name")" = "$app_dir/windshare"
nautilus_link="/usr/lib/$multiarch/nautilus/extensions-4/$nautilus_lib"
test -L "$nautilus_link"
test "$(readlink -f "$nautilus_link")" = "$app_dir/libwindshare_shell.so"

test -f "/usr/share/applications/${app_id}.desktop"
grep -Fq "Exec=$app_dir/windshare" "/usr/share/applications/${app_id}.desktop"
test -f "/usr/share/kio/servicemenus/$service_menu"
test -f "/usr/share/kservices5/ServiceMenus/$service_menu"
test -f "/usr/share/nemo/actions/$nemo_action"
for size in 16x16 24x24 32x32 48x48 128x128 256x256; do
  test -f "/usr/share/icons/hicolor/$size/apps/${app_id}.png"
done
test -f "/usr/share/icons/hicolor/scalable/apps/${app_id}.svg"

copyright="/usr/share/doc/$pkg_name/copyright"
test -f "$copyright"
grep -Fq 'LICENSE' "$copyright"
grep -Fq 'NOTICE' "$copyright"
grep -Fq 'pion-sctp-LICENSE' "$copyright"
grep -Fq 'manrope-OFL.txt' "$copyright"

# Exercise the real `preinst upgrade` + `postinst configure` reinstall lifecycle.
# Use `dpkg -i` directly because `apt-get --reinstall` requires a repo source for already-installed versions;
# dependencies were already resolved by `apt-get install` above.
dpkg -i "$deb_file"
su -l -s /bin/bash smokeuser -c "/usr/bin/$bin_name --host-check"

apt-get remove -y -qq "$pkg_name"
test ! -e "/usr/bin/$bin_name"
test ! -e "$app_dir/windshare"
test ! -e "$nautilus_link"
test ! -e "/usr/share/applications/${app_id}.desktop"
EOF

smoke_docker_args=()
append_docker_network_args smoke_docker_args
append_docker_proxy_args -e smoke_docker_args

for image in "${deb_images[@]}"; do
  printf 'event=linux_desktop_smoke_deb_start image=%s deb=%s host_network=%d\n' "$image" "$deb_name" "$use_host_network"
  docker run --rm --platform "linux/${arch}" "${smoke_docker_args[@]}" -v "$resolved_assets:/assets:ro" "$image" \
    bash -c "$deb_install_script" _ \
    "/assets/$deb_name" "$pkg_name" "$install_subdir" "$bin_name" "$app_id" "$multiarch" \
    "$nautilus_lib" "$service_menu" "$nemo_action"
  printf 'event=linux_desktop_smoke_deb_passed image=%s deb=%s\n' "$image" "$deb_name"
done

# Verify .tar.gz extraction, --user install/host-check/uninstall, and --system install/host-check/uninstall.
read -r -d '' archive_install_script <<'EOF' || true
set -euo pipefail
export DEBIAN_FRONTEND=noninteractive
archive_file="$1"
channel="$2"
install_subdir="$3"
bin_name="$4"
app_id="$5"
multiarch="$6"
nautilus_lib="$7"
service_menu="$8"
nemo_action="$9"
script_name="${10}"
archive_root_dir="${11}"

apt-get -o Acquire::Retries=5 update -qq
apt-get -o Acquire::Retries=5 install -y -qq --no-install-recommends \
  libvulkan1 libxcb1 libxkbcommon0 libxkbcommon-x11-0 python3

extract_dir="/tmp/windshare-archive-extract"
mkdir -p "$extract_dir"
chmod 0755 "$extract_dir"
tar -xzf "$archive_file" -C "$extract_dir"
test "$(stat -c '%a' "$extract_dir")" = "755" || {
  echo "Archive extraction changed $extract_dir mode to $(stat -c '%a' "$extract_dir")" >&2
  exit 1
}
extracted_root="$extract_dir/$archive_root_dir"
test -d "$extracted_root" && test ! -L "$extracted_root" || {
  echo "Expected extracted directory $extracted_root" >&2
  exit 1
}
test "$(stat -c '%a' "$extracted_root")" = "755" || {
  echo "Expected $extracted_root mode 755, got $(stat -c '%a' "$extracted_root")" >&2
  exit 1
}
top_entries=()
while IFS= read -r -d '' entry; do
  top_entries+=("$(basename -- "$entry")")
done < <(find "$extract_dir" -mindepth 1 -maxdepth 1 -print0)
if [[ "${#top_entries[@]}" -ne 1 || "${top_entries[0]}" != "$archive_root_dir" ]]; then
  echo "Expected only $archive_root_dir in $extract_dir, found: ${top_entries[*]}" >&2
  exit 1
fi
for f in windshare libwindshare_host.so libwindshare_shell.so install.sh uninstall.sh README.txt LICENSE NOTICE THIRD_PARTY_LICENSES/pion-sctp-LICENSE THIRD_PARTY_LICENSES/manrope-OFL.txt; do
  test -f "$extracted_root/$f"
done

useradd -m -s /bin/bash smokeuser
su -l -s /bin/bash smokeuser -c "bash \"$extracted_root/install.sh\" --user"
su -l -s /bin/bash smokeuser -c "\"\$HOME/.local/bin/$bin_name\" --host-check"
test -f "/home/smokeuser/.local/share/applications/${app_id}.desktop"
test -x "/home/smokeuser/.local/share/kio/servicemenus/$service_menu"
test -x "/home/smokeuser/.local/share/kservices5/ServiceMenus/$service_menu"
test -f "/home/smokeuser/.local/share/nemo/actions/$nemo_action"
test -x "/home/smokeuser/.local/share/nautilus/scripts/$script_name"
su -l -s /bin/bash smokeuser -c "\"\$HOME/.local/lib/windshare/$channel/uninstall.sh\" --user"
test ! -e "/home/smokeuser/.local/bin/$bin_name"
test ! -e "/home/smokeuser/.local/lib/windshare/$channel"
test ! -e "/home/smokeuser/.local/share/applications/${app_id}.desktop"

bash "$extracted_root/install.sh" --system
su -l -s /bin/bash smokeuser -c "/usr/bin/$bin_name --host-check"
test -f "/usr/share/applications/${app_id}.desktop"
nautilus_link="/usr/lib/$multiarch/nautilus/extensions-4/$nautilus_lib"
test -L "$nautilus_link"
test "$(readlink -f "$nautilus_link")" = "/usr/lib/$install_subdir/libwindshare_shell.so"
"/usr/lib/$install_subdir/uninstall.sh" --system
test ! -e "/usr/bin/$bin_name"
test ! -e "/usr/lib/$install_subdir"
test ! -e "$nautilus_link"
test ! -e "/usr/share/applications/${app_id}.desktop"
EOF

printf 'event=linux_desktop_smoke_archive_start image=%s archive=%s host_network=%d\n' "$archive_image" "$archive_name" "$use_host_network"
docker run --rm --platform "linux/${arch}" "${smoke_docker_args[@]}" -v "$resolved_assets:/assets:ro" "$archive_image" \
  bash -c "$archive_install_script" _ \
  "/assets/$archive_name" "$channel" "$install_subdir" "$bin_name" "$app_id" "$multiarch" \
  "$nautilus_lib" "$service_menu" "$nemo_action" "$script_name" "$archive_root_dir"
printf 'event=linux_desktop_smoke_archive_passed image=%s archive=%s\n' "$archive_image" "$archive_name"
printf 'event=linux_desktop_smoke_passed channel=%s version=%s arch=%s\n' "$channel" "${version:-dev}" "$arch"
