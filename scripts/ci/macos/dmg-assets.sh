#!/usr/bin/env bash

# Keep the release checks independent of the Node packager, even on a retry.
expected_macos_dmg() {
  local version=$1 arch=$2 distribution=$3 suffix
  case "$distribution" in
    notarized) suffix='' ;;
    unnotarized) suffix='-unnotarized' ;;
    *) echo "Unexpected macOS distribution: $distribution" >&2; return 1 ;;
  esac
  if [[ "$version" == dev ]]; then
    printf 'windshare-desktop-dev-darwin-%s-debug%s.dmg\n' "$arch" "$suffix"
  else
    printf 'windshare-desktop-%s-darwin-%s%s.dmg\n' "$version" "$arch" "$suffix"
  fi
}

stage_macos_dmgs() {
  local assets=$1 publish=$2 version=$3 distribution=$4
  local arch dir manifest expected image checksum
  local -a paths=()
  for arch in amd64 arm64; do
    dir="$assets/release-desktop-macos-$arch"
    manifest="SHA256SUMS-desktop-macos-$arch"
    expected="$(expected_macos_dmg "$version" "$arch" "$distribution")" || return 1
    if ! read -r _ image < "$dir/$manifest" || [[ "$image" != "$expected" ]]; then
      echo "Expected $expected in $manifest" >&2
      return 1
    fi
    if [[ ! -f "$dir/$image" || -L "$dir/$image" ]]; then
      echo "Missing or non-regular DMG: $dir/$image" >&2
      return 1
    fi
    # Only one final image belongs in a release manifest. Compare the entire
    # record without letting extra entries select files on the publish runner.
    checksum="$(sha256sum < "$dir/$image")" || return 1
    if ! printf '%s  %s\n' "${checksum%% *}" "$image" | cmp -s - "$dir/$manifest"; then
      echo "Checksum or entry mismatch in $manifest for $image" >&2
      return 1
    fi
    printf 'event=macos_dmg_verified version=%s arch=%s distribution=%s image=%s sha256=%s\n' \
      "$version" "$arch" "$distribution" "$image" "${checksum%% *}" >&2
    paths+=("$dir/$image")
  done
  cp -- "${paths[@]}" "$publish/" || return 1
  printf '%s\n' "${paths[@]##*/}"
}
