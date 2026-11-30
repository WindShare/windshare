#!/usr/bin/env bash
# A source checkout and a release binary bundle share this installation entry.
set -euo pipefail
source_root="$(cd "$(dirname "$0")/../.." && pwd -P)"
destination="${1:-$HOME/.local/bin}"
mkdir -p -- "$destination"
destination="$(cd "$destination" && pwd -P)"

is_canonical_u64() {
  local part="$1"
  local max_u64="18446744073709551615"
  local pattern='^(0|[1-9][0-9]*)$'
  [[ "$part" =~ $pattern ]] || return 1
  if [ "${#part}" -lt "${#max_u64}" ]; then
    return 0
  fi
  if [ "${#part}" -gt "${#max_u64}" ]; then
    return 1
  fi
  [ "$part" = "$max_u64" ] || [[ "$part" < "$max_u64" ]]
}

is_canonical_release_tag() {
  local tag="$1"
  local rest major minor patch
  if [ "${#tag}" -gt 64 ]; then
    return 1
  fi
  case "$tag" in
    v*.*.*) rest="${tag#v}" ;;
    *) return 1 ;;
  esac
  major="${rest%%.*}"
  rest="${rest#*.}"
  minor="${rest%%.*}"
  patch="${rest#*.}"
  case "$patch" in
    *.*) return 1 ;;
  esac
  is_canonical_u64 "$major" && is_canonical_u64 "$minor" && is_canonical_u64 "$patch"
}

resolve_wind_ldflags() (
  export LC_ALL=C
  local name
  while IFS= read -r name; do
    case "$name" in
      GIT_*) unset "$name" ;;
    esac
  done < <(compgen -e)
  export GIT_TERMINAL_PROMPT=0
  command -v git >/dev/null 2>&1 || return 0
  # Require source_root itself to be the Git toplevel so extracted source
  # bundles nested inside an unrelated Git repo never inherit outer history.
  local git_top
  git_top="$(git -C "$source_root" rev-parse --show-toplevel 2>/dev/null || true)"
  git_top="${git_top%$'\r'}"
  [ -n "$git_top" ] || return 0
  git_top="$(cd "$git_top" 2>/dev/null && pwd -P || true)"
  [ "$git_top" = "$source_root" ] || return 0

  local commit
  commit="$(git -C "$source_root" rev-parse --verify HEAD 2>/dev/null || true)"
  commit="${commit%$'\r'}"
  local sha_pattern='^[0-9a-f]{40}$'
  [[ "$commit" =~ $sha_pattern ]] || return 0

  local status_out
  if ! status_out="$(git -C "$source_root" status --porcelain=v1 --untracked-files=all 2>/dev/null)"; then
    return 0
  fi
  local dirty="false"
  local release=""
  if [ -n "$status_out" ]; then
    dirty="true"
  else
    local tag_count=0
    local candidate=""
    local tag
    while IFS= read -r tag; do
      tag="${tag%$'\r'}"
      if is_canonical_release_tag "$tag"; then
        tag_count=$((tag_count + 1))
        candidate="$tag"
      fi
    done < <(git -C "$source_root" tag --points-at HEAD 2>/dev/null || true)
    if [ "$tag_count" -eq 1 ]; then
      release="$candidate"
    fi
  fi

  local pkg="github.com/windshare/windshare/internal/buildinfo"
  if [ -n "$release" ]; then
    printf '%s' "-X ${pkg}.release=${release} -X ${pkg}.commit=${commit} -X ${pkg}.dirty=false"
  else
    printf '%s' "-X ${pkg}.commit=${commit} -X ${pkg}.dirty=${dirty}"
  fi
)

# Source identity takes precedence over untracked executables left by local builds.
if [ -e "$source_root/go.mod" ]; then
  (
    cd "$source_root"
    export GOWORK=off
    go run ./scripts/ci/_piondeps
    ldflags="$(resolve_wind_ldflags)"
    if [ -n "$ldflags" ]; then
      go build -trimpath -buildvcs=false -ldflags "$ldflags" -o "$destination/wind" ./cmd/wind
    else
      go build -trimpath -buildvcs=false -o "$destination/wind" ./cmd/wind
    fi
  )
elif [ -f "$source_root/wind" ]; then
  install -m 0755 -- "$source_root/wind" "$destination/wind"
else
  echo "Expected a complete source checkout/source bundle or a release binary bundle." >&2
  exit 1
fi
echo "Installed $destination/wind. Automatic firewall setup is unavailable on this platform; sharing can use relay."
